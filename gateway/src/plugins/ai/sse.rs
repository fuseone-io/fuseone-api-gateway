// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Server-sent events as APISIX's AI proxy reads a provider's stream: the
//! bytes of complete events are forwarded as they are (an event is complete
//! at a blank line), and each event is parsed for the text, the tool calls
//! and the token usage.

use super::{Protocol, Usage};
use serde_json::Value;

/// A partial event larger than this is dropped (APISIX's 1 MiB).
const MAX_PARTIAL: usize = 1024 * 1024;

/// Cuts a byte stream at event boundaries (`\n\n` or `\r\n\r\n`).
#[derive(Debug, Default)]
pub struct Splitter {
    rest: Vec<u8>,
}

impl Splitter {
    /// Adds a chunk; returns the bytes of the events it completes.
    pub fn push(&mut self, chunk: &[u8]) -> Vec<u8> {
        self.rest.extend_from_slice(chunk);
        let end = last_boundary(&self.rest);
        let complete = match end {
            Some(end) => {
                let tail = self.rest.split_off(end);
                std::mem::replace(&mut self.rest, tail)
            }
            None => Vec::new(),
        };
        if self.rest.len() > MAX_PARTIAL {
            log::warn!("ai-proxy: dropping a partial SSE event over 1 MiB");
            self.rest.clear();
        }
        complete
    }

    /// Bytes of an event the stream never finished.
    pub fn leftover(&self) -> &[u8] {
        &self.rest
    }
}

/// The end of the last `\n\n` or `\r\n\r\n` in `b`.
fn last_boundary(b: &[u8]) -> Option<usize> {
    let lf = b.windows(2).rposition(|w| w == b"\n\n").map(|i| i + 2);
    let crlf = b.windows(4).rposition(|w| w == b"\r\n\r\n").map(|i| i + 4);
    lf.max(crlf)
}

/// One event: its type (`message` unless named) and its data lines.
#[derive(Debug, Clone, PartialEq)]
pub struct Event {
    pub kind: String,
    pub data: String,
}

/// The events in `bytes` (complete events, as [`Splitter::push`] gives).
pub fn parse(bytes: &[u8]) -> Vec<Event> {
    let text = String::from_utf8_lossy(bytes);
    let mut events = Vec::new();
    let mut kind: Option<String> = None;
    let mut data: Vec<String> = Vec::new();
    let mut fields = false;
    let mut flush = |kind: &mut Option<String>, data: &mut Vec<String>, fields: &mut bool| {
        if *fields {
            events.push(Event {
                kind: kind.take().unwrap_or_else(|| "message".into()),
                data: data.join("\n"),
            });
        }
        *kind = None;
        data.clear();
        *fields = false;
    };
    for line in text.split('\n') {
        let line = line.strip_suffix('\r').unwrap_or(line);
        if line.is_empty() {
            flush(&mut kind, &mut data, &mut fields);
            continue;
        }
        if line.starts_with(':') {
            continue;
        }
        let Some((field, value)) = line.split_once(':') else {
            continue;
        };
        let value = value.strip_prefix(' ').unwrap_or(value);
        fields = true;
        match field.to_ascii_lowercase().as_str() {
            "data" => data.push(value.to_string()),
            "event" => kind = Some(value.to_string()),
            _ => {}
        }
    }
    flush(&mut kind, &mut data, &mut fields);
    events
}

/// What a stream told so far.
#[derive(Debug, Default)]
pub struct StreamState {
    pub texts: Vec<String>,
    pub usage: Option<Usage>,
    /// The provider's usage, merged across events (later fields win).
    pub raw_usage: Option<Value>,
    pub has_tool_calls: bool,
    pub done: bool,
    /// The provider reported an error in the stream.
    pub failed: bool,
}

impl StreamState {
    /// Reads one event of a stream in `protocol`.
    pub fn read(&mut self, protocol: Protocol, event: &Event) {
        match protocol {
            Protocol::OpenaiChat => self.openai(event),
            Protocol::AnthropicMessages => self.anthropic(event),
            _ => {}
        }
    }

    fn add_usage(&mut self, usage: Usage) {
        let u = self.usage.get_or_insert_with(Usage::default);
        u.merge(&usage);
    }

    fn merge_raw(&mut self, raw: &Value) {
        match (&mut self.raw_usage, raw.as_object()) {
            (Some(Value::Object(mine)), Some(theirs)) => {
                for (k, v) in theirs {
                    mine.insert(k.clone(), v.clone());
                }
            }
            _ => self.raw_usage = Some(raw.clone()),
        }
    }

    fn openai(&mut self, event: &Event) {
        if event.kind != "message" || event.data.trim().is_empty() {
            return;
        }
        if event.data == "[DONE]" {
            self.done = true;
            return;
        }
        let Ok(data) = serde_json::from_str::<Value>(&event.data) else {
            log::warn!("ai-proxy: SSE data is not JSON");
            return;
        };
        for choice in data
            .get("choices")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
        {
            let delta = choice.get("delta");
            if let Some(text) = delta.and_then(|d| d.get("content")).and_then(Value::as_str) {
                self.texts.push(text.to_string());
            }
            let tools = delta.and_then(|d| d.get("tool_calls"));
            if tools
                .and_then(Value::as_array)
                .is_some_and(|t| !t.is_empty())
                || tools
                    .and_then(Value::as_object)
                    .is_some_and(|t| !t.is_empty())
            {
                self.has_tool_calls = true;
            }
        }
        if let Some(u) = data.get("usage").filter(|u| u.is_object()) {
            self.merge_raw(u);
            self.add_usage(Usage::openai(u, false));
        }
        if data.get("error").is_some_and(Value::is_object) {
            self.failed = true;
        }
    }

    fn anthropic(&mut self, event: &Event) {
        let data = serde_json::from_str::<Value>(&event.data).unwrap_or(Value::Null);
        match event.kind.as_str() {
            "content_block_delta" => {
                let delta = data.get("delta");
                if delta.and_then(|d| d.get("type")).and_then(Value::as_str) == Some("text_delta") {
                    if let Some(t) = delta.and_then(|d| d.get("text")).and_then(Value::as_str) {
                        self.texts.push(t.to_string());
                    }
                }
            }
            "content_block_start" => {
                let block = data.get("content_block");
                if block.and_then(|b| b.get("type")).and_then(Value::as_str) == Some("tool_use") {
                    self.has_tool_calls = true;
                }
            }
            "message_start" | "message_delta" => {
                let raw = if event.kind == "message_start" {
                    data.get("message").and_then(|m| m.get("usage"))
                } else {
                    data.get("usage")
                };
                if let Some(raw) = raw.filter(|u| u.is_object()) {
                    self.merge_raw(raw);
                    let merged = self.raw_usage.clone().unwrap_or_default();
                    self.usage = Some(Usage::anthropic(&merged));
                }
            }
            "message_stop" => self.done = true,
            "error" => {
                self.done = true;
                self.failed = true;
            }
            _ => {}
        }
    }

    /// Reads one frame of a Bedrock ConverseStream (AWS event stream).
    pub fn read_frame(&mut self, frame: &super::eventstream::Frame) {
        if matches!(frame.header(":message-type"), Some("exception" | "error")) {
            log::warn!(
                "ai-proxy: Bedrock streaming exception: type={}",
                frame
                    .header(":exception-type")
                    .or(frame.header(":error-code"))
                    .unwrap_or("unknown")
            );
            self.done = true;
            return;
        }
        let data = || serde_json::from_slice::<Value>(&frame.payload).ok();
        match frame.header(":event-type") {
            Some("contentBlockDelta") => {
                if let Some(t) = data()
                    .as_ref()
                    .and_then(|d| d.get("delta"))
                    .and_then(|d| d.get("text"))
                    .and_then(Value::as_str)
                {
                    self.texts.push(t.to_string());
                }
            }
            Some("messageStop") => self.done = true,
            Some("metadata") => {
                if let Some(u) = data()
                    .and_then(|d| d.get("usage").cloned())
                    .filter(Value::is_object)
                {
                    self.merge_raw(&u);
                    self.add_usage(Usage::bedrock(&u));
                    self.done = true;
                }
            }
            _ => {}
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn splits_at_the_last_blank_line_and_keeps_the_rest() {
        let mut s = Splitter::default();
        assert_eq!(s.push(b"data: a\n\ndata: b"), b"data: a\n\n");
        assert_eq!(s.leftover(), b"data: b");
        assert_eq!(s.push(b"\n\n: c\r\n\r\nda"), b"data: b\n\n: c\r\n\r\n");
        assert_eq!(s.push(b"ta: x"), b"");
        assert_eq!(s.leftover(), b"data: x");
    }

    #[test]
    fn parses_fields_like_the_sse_spec() {
        let events = parse(
            b": comment\nevent: ping\ndata: a\ndata:b\nid: 1\n\ndata: [DONE]\r\n\r\nnocolon\n\n",
        );
        assert_eq!(
            events,
            vec![
                Event {
                    kind: "ping".into(),
                    data: "a\nb".into()
                },
                Event {
                    kind: "message".into(),
                    data: "[DONE]".into()
                },
            ]
        );
    }

    #[test]
    fn reads_openai_text_tools_and_usage() {
        let mut st = StreamState::default();
        let bytes = concat!(
            "data: {\"choices\":[{\"delta\":{\"content\":\"one \"}}]}\n\n",
            "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"id\":\"t\"}]}}]}\n\n",
            "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":5}}\n\n",
            "data: [DONE]\n\n"
        );
        for e in parse(bytes.as_bytes()) {
            st.read(Protocol::OpenaiChat, &e);
        }
        assert_eq!(st.texts, ["one "]);
        assert!(st.has_tool_calls && st.done && !st.failed);
        let u = st.usage.unwrap();
        assert_eq!((u.prompt, u.completion, u.total), (3, 5, 8));
    }

    #[test]
    fn reads_anthropic_events_merging_usage() {
        let mut st = StreamState::default();
        let bytes = concat!(
            "event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":4,\"cache_read_input_tokens\":2,\"output_tokens\":1}}}\n\n",
            "event: content_block_delta\ndata: {\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n",
            "event: message_delta\ndata: {\"usage\":{\"output_tokens\":5}}\n\n",
            "event: message_stop\ndata: {}\n\n"
        );
        for e in parse(bytes.as_bytes()) {
            st.read(Protocol::AnthropicMessages, &e);
        }
        let u = st.usage.unwrap();
        assert_eq!(
            (u.prompt, u.completion, u.total, u.cache_read),
            (6, 5, 11, 2)
        );
        assert_eq!(st.texts, ["hi"]);
        assert!(st.done);
    }

    #[test]
    fn reads_bedrock_frames() {
        use super::super::eventstream::{encode, Splitter as Frames};
        let ev = |kind: &str, payload: &str| {
            encode(
                &[(":event-type", kind), (":message-type", "event")],
                payload.as_bytes(),
            )
        };
        let mut bytes = ev("messageStart", r#"{"role":"assistant"}"#);
        bytes.extend(ev(
            "contentBlockDelta",
            r#"{"delta":{"text":"Ol"},"contentBlockIndex":0}"#,
        ));
        bytes.extend(ev(
            "contentBlockDelta",
            r#"{"delta":{"text":"á"},"contentBlockIndex":0}"#,
        ));
        bytes.extend(ev("messageStop", r#"{"stopReason":"end_turn"}"#));
        bytes.extend(ev(
            "metadata",
            r#"{"usage":{"inputTokens":5,"outputTokens":2,"totalTokens":7}}"#,
        ));
        let mut st = StreamState::default();
        for f in Frames::default().push(&bytes) {
            st.read_frame(&f);
        }
        assert_eq!(st.texts.concat(), "Olá");
        let u = st.usage.unwrap();
        assert_eq!((u.prompt, u.completion, u.total), (5, 2, 7));
        assert!(st.done && !st.failed);
        let mut st = StreamState::default();
        let exc = encode(
            &[
                (":message-type", "exception"),
                (":exception-type", "throttlingException"),
            ],
            b"{}",
        );
        for f in Frames::default().push(&exc) {
            st.read_frame(&f);
        }
        assert!(st.done);
    }
}
