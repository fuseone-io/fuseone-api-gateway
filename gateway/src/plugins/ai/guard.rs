// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! What the guard plugins share (ai-lakera-guard, ai-aws-content-moderation,
//! ai-aliyun-content-moderation): APISIX's protocol helpers for moderation
//! (the text of each role, refusals shaped as each protocol's answer, SSE
//! as `ai-transport/sse.lua` writes it) and the response filters that the
//! AI answer goes through (APISIX's `lua_body_filter`).

use super::{AiCtx, Protocol};
use crate::plugins::{BodySource, PartFuture, PluginCtx, Reply};
use serde_json::{json, Map, Value};
use std::future::Future;
use std::pin::Pin;

/// What a response filter makes of a part of the answer.
pub enum Verdict {
    /// The part goes on as it is.
    Pass,
    /// The part is replaced.
    Replace(Vec<u8>),
    /// The answer ends with this body, with this status when it is not sent
    /// yet (`None` keeps it, as `ngx.OK` does).
    Stop(Option<u16>, Vec<u8>),
}

pub type GuardFuture<'a> = Pin<Box<dyn Future<Output = Verdict> + Send + 'a>>;

/// A guard's response filter, made for one request in its access phase.
pub trait ResponseGuard: Send + Sync {
    /// Filters one part of the answer (all of it when not streamed; an
    /// empty part at the end of a stream). `status` is the answer's.
    fn filter<'a>(
        &'a mut self,
        ctx: &'a mut PluginCtx,
        status: u16,
        body: &'a [u8],
    ) -> GuardFuture<'a>;
}

/// The guards of a request, in the order their plugins ran.
#[derive(Default)]
pub struct Guards(pub Vec<Box<dyn ResponseGuard>>);

impl std::fmt::Debug for Guards {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "Guards({})", self.0.len())
    }
}

fn ai(ctx: &mut PluginCtx) -> &mut AiCtx {
    ctx.ai.get_or_insert_with(Default::default)
}

/// Adds a response filter to the request.
pub fn add(ctx: &mut PluginCtx, guard: Box<dyn ResponseGuard>) {
    ai(ctx).guards.0.push(guard);
}

pub fn active(ctx: &PluginCtx) -> bool {
    ctx.ai.as_ref().is_some_and(|a| !a.guards.0.is_empty())
}

/// A part after the filters, and whether one of them ended the answer (with
/// the status it set, if any).
pub struct Filtered {
    pub body: Vec<u8>,
    pub stop: Option<Option<u16>>,
}

/// Runs the response filters on one part, as `plugin.lua_response_filter`.
pub async fn run(ctx: &mut PluginCtx, status: u16, body: Vec<u8>) -> Filtered {
    let mut guards = std::mem::take(&mut ai(ctx).guards);
    let mut out = Filtered { body, stop: None };
    for g in guards.0.iter_mut() {
        let verdict = g.filter(ctx, status, &out.body).await;
        match verdict {
            Verdict::Pass => {}
            Verdict::Replace(b) => out.body = b,
            Verdict::Stop(s, b) => {
                out.body = b;
                out.stop = Some(s);
                break;
            }
        }
    }
    ai(ctx).guards = guards;
    out
}

/// A streamed answer going through the response filters, part by part, and
/// once more with nothing when the stream ends without its last event.
pub struct Guarded {
    inner: Box<dyn BodySource>,
    status: u16,
    over: bool,
}

impl Guarded {
    pub fn new(inner: Box<dyn BodySource>, status: u16) -> Self {
        Guarded {
            inner,
            status,
            over: false,
        }
    }
}

impl BodySource for Guarded {
    fn next<'a>(&'a mut self, ctx: &'a mut PluginCtx) -> PartFuture<'a> {
        Box::pin(async move {
            loop {
                if self.over {
                    return None;
                }
                match self.inner.next(ctx).await {
                    Some(Ok(b)) => {
                        let f = run(ctx, self.status, b.to_vec()).await;
                        if f.stop.is_some() {
                            self.over = true;
                        }
                        if f.body.is_empty() {
                            continue;
                        }
                        return Some(Ok(f.body.into()));
                    }
                    Some(Err(e)) => return Some(Err(e)),
                    None => {
                        self.over = true;
                        let a = ai(ctx);
                        if a.done {
                            return None;
                        }
                        a.done = true;
                        a.text_ready = true;
                        let f = run(ctx, self.status, Vec::new()).await;
                        return (!f.body.is_empty()).then(|| Ok(f.body.into()));
                    }
                }
            }
        })
    }
}

/// What a refusal needs to know of the request.
pub struct Shape {
    pub protocol: Option<Protocol>,
    pub model: Option<String>,
    pub stream: bool,
    pub usage: Option<Value>,
}

impl Shape {
    pub fn of(ctx: &PluginCtx) -> Shape {
        let a = ctx.ai.as_deref();
        Shape {
            protocol: a.and_then(|a| a.client_protocol),
            model: a.map(|a| a.request_model.clone()).filter(|m| !m.is_empty()),
            stream: a.is_some_and(|a| a.stream),
            usage: a.and_then(|a| a.raw_usage.clone()),
        }
    }

    /// `build_deny_response` of the client's protocol.
    pub fn deny(&self, text: &str) -> String {
        let Some(p) = self.protocol else {
            return text.to_string();
        };
        let usage = self.usage.clone().unwrap_or_else(|| empty_usage(p));
        deny_response(p, text, self.model.as_deref(), &usage, self.stream)
    }
}

/// `binding.on_unsupported`: an answer when `fail_mode` is `error`, else a
/// log line and nothing.
pub fn unsupported(
    mode: &str,
    plugin: &str,
    reason: &str,
    status: u16,
    body: &str,
) -> Option<Reply> {
    if mode == "error" {
        return Some(super::text_reply(status, body));
    }
    let mut why: String = reason
        .chars()
        .map(|c| if c.is_control() { ' ' } else { c })
        .collect();
    if why.len() > 256 {
        let mut cut = 256;
        while !why.is_char_boundary(cut) {
            cut -= 1;
        }
        why.truncate(cut);
    }
    if mode == "warn" {
        log::warn!("{plugin} skipped: {why}");
    } else {
        log::info!("{plugin} skipped: {why}");
    }
    None
}

/// Checks a `fail_mode` value.
pub fn fail_mode(v: &str) -> bool {
    matches!(v, "skip" | "warn" | "error")
}

/// The protocol whose helpers serve a client protocol.
pub fn helpers(p: Protocol) -> Protocol {
    match p {
        Protocol::AnthropicCountTokens => Protocol::AnthropicMessages,
        other => other,
    }
}

fn str_of(v: &Value) -> Option<String> {
    v.as_str().map(str::to_string)
}

fn items(v: Option<&Value>) -> &[Value] {
    v.and_then(Value::as_array).map_or(&[], Vec::as_slice)
}

/// A chat or Anthropic message's text: a string, or its parts of type text.
fn message_text(out: &mut Vec<String>, m: &Value) {
    match m.get("content") {
        Some(Value::String(s)) => out.push(s.clone()),
        Some(Value::Array(parts)) => out.extend(
            parts
                .iter()
                .filter(|p| p.get("type").and_then(Value::as_str) == Some("text"))
                .filter_map(|p| p.get("text").and_then(str_of)),
        ),
        _ => {}
    }
}

/// Bedrock blocks with a text.
fn block_texts(out: &mut Vec<String>, blocks: Option<&Value>) {
    out.extend(
        items(blocks)
            .iter()
            .filter_map(|b| b.get("text").and_then(str_of)),
    );
}

/// A Responses input item's text (`append_item_text`).
fn item_text(out: &mut Vec<String>, item: &Value) {
    match item {
        Value::String(s) => out.push(s.clone()),
        Value::Object(o) => match o.get("content") {
            Some(Value::String(s)) => out.push(s.clone()),
            Some(Value::Array(parts)) => {
                out.extend(parts.iter().filter_map(|p| p.get("text").and_then(str_of)))
            }
            Some(_) => {}
            None => match (o.get("text"), o.get("output")) {
                (Some(Value::String(t)), _) => out.push(t.clone()),
                (_, Some(Value::String(t))) => out.push(t.clone()),
                (_, Some(Value::Array(parts))) => {
                    out.extend(parts.iter().filter_map(|p| p.get("text").and_then(str_of)))
                }
                _ => {}
            },
        },
        _ => {}
    }
}

fn embeddings_input(body: &Value) -> Vec<String> {
    match body.get("input") {
        Some(Value::String(s)) => vec![s.clone()],
        Some(Value::Array(a)) => a.iter().filter_map(str_of).collect(),
        _ => Vec::new(),
    }
}

/// `extract_request_content`: every text of the request, or `None` when
/// the protocol has no such helper.
pub fn request_content(p: Protocol, body: &Value) -> Option<Vec<String>> {
    let mut out = Vec::new();
    match helpers(p) {
        Protocol::OpenaiChat | Protocol::AnthropicMessages => {
            for m in items(body.get("messages")) {
                message_text(&mut out, m);
            }
        }
        Protocol::OpenaiResponses => {
            match body.get("input") {
                Some(Value::String(s)) => out.push(s.clone()),
                Some(Value::Array(a)) => {
                    for item in a {
                        item_text(&mut out, item);
                    }
                }
                _ => {}
            }
            if let Some(s) = body.get("instructions").and_then(str_of) {
                out.push(s);
            }
        }
        Protocol::OpenaiEmbeddings => out = embeddings_input(body),
        Protocol::BedrockConverse => {
            block_texts(&mut out, body.get("system"));
            for m in items(body.get("messages")) {
                block_texts(&mut out, m.get("content"));
            }
        }
        Protocol::Passthrough => {}
        _ => return None,
    }
    Some(out)
}

/// `extract_turn_content`: the texts of the messages in `roles` (every one
/// with `all`, else the last block of them), or `None` when the protocol
/// cannot tell roles.
pub fn turn_content(p: Protocol, body: &Value, all: bool, roles: &[String]) -> Option<Vec<String>> {
    let has = |r: &str| roles.iter().any(|x| x == r);
    let p = helpers(p);
    let mut out = Vec::new();
    let pick = |list: &[Value], matches: &dyn Fn(&Value) -> bool| -> Vec<usize> {
        let start = if all {
            0
        } else {
            match list.iter().rposition(|m| !matches(m)) {
                Some(i) if i + 1 == list.len() => return Vec::new(),
                Some(i) => i + 1,
                None if list.is_empty() => return Vec::new(),
                None => 0,
            }
        };
        (start..list.len()).filter(|&i| matches(&list[i])).collect()
    };
    let role_in = |m: &Value| m.get("role").and_then(Value::as_str).is_some_and(&has);
    match p {
        Protocol::OpenaiChat | Protocol::AnthropicMessages | Protocol::BedrockConverse => {
            let list = items(body.get("messages"));
            for i in pick(list, &role_in) {
                if p == Protocol::BedrockConverse {
                    block_texts(&mut out, list[i].get("content"));
                } else {
                    message_text(&mut out, &list[i]);
                }
            }
        }
        Protocol::OpenaiResponses => match body.get("input") {
            Some(Value::String(s)) => {
                if has("user") {
                    out.push(s.clone());
                }
            }
            Some(Value::Array(list)) => {
                let matches = |item: &Value| match item {
                    Value::String(_) => has("user"),
                    Value::Object(o) => match o.get("role") {
                        Some(r) => r.as_str().is_some_and(&has),
                        None => {
                            has("tool")
                                && o.get("type").and_then(Value::as_str)
                                    == Some("function_call_output")
                        }
                    },
                    _ => false,
                };
                for i in pick(list, &matches) {
                    item_text(&mut out, &list[i]);
                }
            }
            _ => {}
        },
        Protocol::OpenaiEmbeddings => {
            if has("user") {
                out = embeddings_input(body);
            }
        }
        _ => return None,
    }
    Some(out)
}

const SYSTEM_ROLES: [&str; 2] = ["system", "developer"];

/// `extract_system_content`: the system prompt's texts, or `None`.
pub fn system_content(p: Protocol, body: &Value) -> Option<Vec<String>> {
    let mut out = Vec::new();
    let system_role = |m: &Value| {
        m.get("role")
            .and_then(Value::as_str)
            .is_some_and(|r| SYSTEM_ROLES.contains(&r))
    };
    match helpers(p) {
        Protocol::OpenaiChat => {
            for m in items(body.get("messages"))
                .iter()
                .filter(|m| system_role(m))
            {
                message_text(&mut out, m);
            }
        }
        Protocol::AnthropicMessages => match body.get("system") {
            Some(Value::String(s)) => out.push(s.clone()),
            Some(Value::Array(blocks)) => out.extend(
                blocks
                    .iter()
                    .filter(|b| b.get("type").and_then(Value::as_str) == Some("text"))
                    .filter_map(|b| b.get("text").and_then(str_of)),
            ),
            _ => {}
        },
        Protocol::OpenaiResponses => {
            if let Some(s) = body.get("instructions").and_then(str_of) {
                out.push(s);
            }
            if let Some(Value::Array(list)) = body.get("input") {
                for item in list.iter().filter(|i| i.is_object() && system_role(i)) {
                    item_text(&mut out, item);
                }
            }
        }
        Protocol::BedrockConverse => block_texts(&mut out, body.get("system")),
        Protocol::OpenaiEmbeddings => {}
        _ => return None,
    }
    Some(out)
}

/// `empty_usage` of a protocol.
pub fn empty_usage(p: Protocol) -> Value {
    match helpers(p) {
        Protocol::AnthropicMessages => json!({"input_tokens": 0, "output_tokens": 0}),
        Protocol::OpenaiResponses => {
            json!({"input_tokens": 0, "output_tokens": 0, "total_tokens": 0})
        }
        Protocol::BedrockConverse => json!({"inputTokens": 0, "outputTokens": 0, "totalTokens": 0}),
        _ => json!({"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}),
    }
}

fn enc(v: &Value) -> String {
    crate::lua::cjson_encode(v)
}

fn uuid() -> String {
    crate::plugins::transform::request_id::uuid_v4()
}

/// Sets `model` when there is one (a nil field is left out).
fn with_model(mut v: Value, model: Option<&str>) -> Value {
    if let (Some(m), Value::Object(o)) = (model, &mut v) {
        o.insert("model".into(), Value::String(m.into()));
    }
    v
}

fn event(kind: &str, data: String) -> Event {
    Event {
        kind: kind.into(),
        data,
        id: None,
        retry: None,
    }
}

/// `build_deny_response`: a refusal shaped as the protocol's answer.
pub fn deny_response(
    p: Protocol,
    text: &str,
    model: Option<&str>,
    usage: &Value,
    stream: bool,
) -> String {
    match helpers(p) {
        Protocol::OpenaiChat if stream => {
            let data = with_model(
                json!({
                    "id": uuid(),
                    "object": "chat.completion.chunk",
                    "choices": [{"index": 0, "delta": {"content": text}, "finish_reason": "stop"}],
                    "usage": usage,
                }),
                model,
            );
            format!("data: {}\n\ndata: [DONE]", enc(&data))
        }
        Protocol::OpenaiChat => enc(&with_model(
            json!({
                "id": uuid(),
                "object": "chat.completion",
                "choices": [{"index": 0, "message": {"role": "assistant", "content": text}, "finish_reason": "stop"}],
                "usage": usage,
            }),
            model,
        )),
        Protocol::AnthropicMessages if stream => {
            let start = json!({
                "type": "message_start",
                "message": with_model(json!({
                    "id": uuid(), "type": "message", "role": "assistant",
                    "content": [], "usage": usage,
                }), model),
            });
            [
                event("message_start", enc(&start)),
                event(
                    "content_block_start",
                    enc(&json!({"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}})),
                ),
                event(
                    "content_block_delta",
                    enc(&json!({"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": text}})),
                ),
                event(
                    "content_block_stop",
                    enc(&json!({"type": "content_block_stop", "index": 0})),
                ),
                event(
                    "message_delta",
                    enc(&json!({"type": "message_delta", "delta": {"stop_reason": "end_turn"}, "usage": usage})),
                ),
                event("message_stop", "{}".into()),
            ]
            .iter()
            .map(sse_encode)
            .collect()
        }
        Protocol::AnthropicMessages => enc(&with_model(
            json!({
                "id": uuid(), "type": "message", "role": "assistant",
                "content": [{"type": "text", "text": text}],
                "stop_reason": "end_turn", "usage": usage,
            }),
            model,
        )),
        Protocol::OpenaiResponses => {
            let response = with_model(
                json!({
                    "id": uuid(), "object": "response", "status": "completed",
                    "output": [{"type": "message", "role": "assistant",
                        "content": [{"type": "output_text", "text": text}]}],
                    "usage": usage,
                }),
                model,
            );
            if stream {
                format!(
                    "event: response.output_text.delta\ndata: {}\n\nevent: response.completed\ndata: {}\n\n",
                    enc(&json!({"type": "response.output_text.delta", "delta": text})),
                    enc(&json!({"type": "response.completed", "response": response})),
                )
            } else {
                enc(&response)
            }
        }
        Protocol::OpenaiEmbeddings => {
            enc(&json!({"error": {"message": text, "type": "content_policy_violation"}}))
        }
        Protocol::BedrockConverse => enc(&json!({
            "output": {"message": {"role": "assistant", "content": [{"text": text}]}},
            "stopReason": "end_turn",
            "usage": usage,
        })),
        _ => String::new(),
    }
}

/// `build_moderation_event`: an event carrying the risk level at the end of
/// a stream, for protocols that have one.
pub fn moderation_event(
    p: Protocol,
    risk_level: &str,
    deny_message: &str,
    model: Option<&str>,
    delta: &Value,
) -> Option<Event> {
    match helpers(p) {
        Protocol::OpenaiChat => Some(event(
            "message",
            enc(&with_model(
                json!({
                    "id": uuid(),
                    "object": "chat.completion.chunk",
                    "created": crate::cloud::now_secs(),
                    "choices": [],
                    "usage": empty_usage(Protocol::OpenaiChat),
                    "risk_level": risk_level,
                    "deny_message": deny_message,
                }),
                model,
            )),
        )),
        Protocol::AnthropicMessages => Some(event(
            "message_delta",
            enc(&json!({
                "type": "message_delta",
                "delta": delta,
                "usage": empty_usage(Protocol::AnthropicMessages),
                "risk_level": risk_level,
                "deny_message": deny_message,
            })),
        )),
        _ => None,
    }
}

/// `is_data_event`.
pub fn is_data_event(p: Protocol, e: &Event) -> bool {
    match helpers(p) {
        Protocol::OpenaiChat => e.kind == "message" && e.data != "[DONE]",
        Protocol::AnthropicMessages => e.kind == "content_block_delta" || e.kind == "message_delta",
        Protocol::OpenaiResponses => e.kind == "response.completed",
        _ => false,
    }
}

/// `is_done_event`.
pub fn is_done_event(p: Protocol, e: &Event) -> bool {
    match helpers(p) {
        Protocol::OpenaiChat => e.data == "[DONE]",
        Protocol::AnthropicMessages => e.kind == "message_stop",
        Protocol::OpenaiResponses => e.kind == "response.completed",
        _ => false,
    }
}

/// `build_done_event`, as each protocol writes it (OpenAI's without the
/// blank line that ends an event).
pub fn done_event(p: Protocol) -> Option<String> {
    match helpers(p) {
        Protocol::OpenaiChat => Some("data: [DONE]".into()),
        Protocol::AnthropicMessages => Some(sse_encode(&event("message_stop", "{}".into()))),
        Protocol::OpenaiResponses => Some(sse_encode(&event(
            "response.completed",
            enc(
                &json!({"type": "response.completed", "response": {"status": "completed", "output": []}}),
            ),
        ))),
        _ => None,
    }
}

/// `build_simple_request`: a request with a system prompt and a user text.
pub fn simple_request(
    p: Protocol,
    system: Option<&str>,
    user: &str,
    options: &Map<String, Value>,
) -> Value {
    let model = options.get("model").cloned();
    let mut body = match helpers(p) {
        Protocol::AnthropicMessages => {
            let mut b = json!({
                "messages": [{"role": "user", "content": user}],
                "stream": false,
                "max_tokens": options.get("max_tokens").cloned().unwrap_or(json!(4096)),
            });
            if let Some(s) = system {
                b["system"] = json!(s);
            }
            b
        }
        Protocol::OpenaiResponses => {
            let mut b = json!({"input": user, "stream": false});
            if let Some(s) = system {
                b["instructions"] = json!(s);
            }
            b
        }
        Protocol::OpenaiEmbeddings => json!({"input": user}),
        Protocol::BedrockConverse => {
            let mut b = json!({"messages": [{"role": "user", "content": [{"text": user}]}]});
            if let Some(s) = system {
                b["system"] = json!([{"text": s}]);
            }
            if let Some(n) = options.get("max_tokens") {
                b["inferenceConfig"] = json!({"maxTokens": n});
            }
            return b;
        }
        Protocol::Passthrough => return json!({}),
        _ => {
            let mut messages = Vec::new();
            if let Some(s) = system {
                messages.push(json!({"role": "system", "content": s}));
            }
            messages.push(json!({"role": "user", "content": user}));
            json!({"messages": messages, "stream": false})
        }
    };
    if let (Some(m), Value::Object(o)) = (model, &mut body) {
        o.insert("model".into(), m);
    }
    body
}

/// `extract_response_text` of a plain answer.
pub fn response_text(p: Protocol, v: &Value) -> Option<String> {
    let joined = |t: Vec<String>| (!t.is_empty()).then(|| t.join(" "));
    match helpers(p) {
        Protocol::OpenaiChat => {
            let choices = v.get("choices")?.as_array().filter(|c| !c.is_empty())?;
            Some(
                choices
                    .iter()
                    .filter_map(|c| c.get("message")?.get("content")?.as_str())
                    .collect::<Vec<_>>()
                    .join(" "),
            )
        }
        Protocol::AnthropicMessages => joined(
            items(v.get("content"))
                .iter()
                .filter(|b| b.get("type").and_then(Value::as_str) == Some("text"))
                .filter_map(|b| b.get("text").and_then(str_of))
                .collect(),
        ),
        Protocol::OpenaiResponses => joined(
            items(v.get("output"))
                .iter()
                .filter(|i| i.get("type").and_then(Value::as_str) == Some("message"))
                .flat_map(|i| items(i.get("content")).iter())
                .filter(|p| p.get("type").and_then(Value::as_str) == Some("output_text"))
                .filter_map(|p| p.get("text").and_then(str_of))
                .collect(),
        ),
        Protocol::BedrockConverse => {
            let mut t = Vec::new();
            block_texts(&mut t, v.pointer("/output/message/content"));
            joined(t)
        }
        _ => None,
    }
}

/// An event as `sse.lua` reads it.
#[derive(Debug, Clone, PartialEq)]
pub struct Event {
    pub kind: String,
    pub data: String,
    pub id: Option<String>,
    pub retry: Option<String>,
}

fn parse_raw_event(raw: &str) -> Option<Event> {
    let mut e = event("message", String::new());
    let mut data: Vec<&str> = Vec::new();
    let mut any = false;
    for line in raw.split('\n') {
        let line = line.strip_suffix('\r').unwrap_or(line);
        let Some(colon) = line.find(':') else {
            continue;
        };
        if colon == 0 {
            continue;
        }
        let name = line[..colon].to_ascii_lowercase();
        let value = &line[colon + 1..];
        let value = value.strip_prefix(' ').unwrap_or(value);
        any = true;
        match name.as_str() {
            "data" => data.push(value),
            "event" => e.kind = value.to_string(),
            "id" => e.id = Some(value.to_string()),
            "retry" => {
                e.retry = value
                    .trim()
                    .parse::<f64>()
                    .ok()
                    .map(|_| value.trim().to_string())
            }
            _ => {}
        }
    }
    e.data = data.join("\n");
    any.then_some(e)
}

/// `sse.decode`: the events of a chunk (the last may lack its blank line).
pub fn sse_decode(chunk: &[u8]) -> Vec<Event> {
    let text = String::from_utf8_lossy(chunk);
    let mut rest: &str = &text;
    let mut out = Vec::new();
    while !rest.is_empty() {
        let lf = rest.find("\n\n");
        let crlf = rest.find("\r\n\r\n");
        let (end, next) = match (lf, crlf) {
            (Some(a), Some(b)) if a <= b => (a, a + 2),
            (Some(_), Some(b)) => (b, b + 4),
            (Some(a), None) => (a, a + 2),
            (None, Some(b)) => (b, b + 4),
            (None, None) => {
                out.extend(parse_raw_event(rest));
                break;
            }
        };
        out.extend(parse_raw_event(&rest[..end]));
        rest = &rest[next..];
    }
    out
}

/// `sse.encode`.
pub fn sse_encode(e: &Event) -> String {
    let mut parts = Vec::new();
    if e.kind != "message" {
        parts.push(format!("event: {}", e.kind));
    }
    if let Some(id) = &e.id {
        parts.push(format!("id: {id}"));
    }
    if let Some(r) = &e.retry {
        parts.push(format!("retry: {r}"));
    }
    for line in e.data.split('\n') {
        parts.push(format!("data: {line}"));
    }
    parts.join("\n") + "\n\n"
}

#[cfg(test)]
mod tests {
    use super::*;

    fn roles(r: &[&str]) -> Vec<String> {
        r.iter().map(|s| s.to_string()).collect()
    }

    #[test]
    fn fail_mode_error_answers_and_the_others_pass() {
        let r = unsupported("error", "p", "why", 400, "no").unwrap();
        assert_eq!((r.status, r.body.as_str()), (400, "no"));
        assert!(unsupported("skip", "p", "why", 400, "no").is_none());
        assert!(unsupported("warn", "p", "why", 400, "no").is_none());
    }

    #[test]
    fn turn_content_takes_the_last_block_or_all() {
        let body = json!({"messages": [
            {"role": "system", "content": "sys"},
            {"role": "user", "content": "u1"},
            {"role": "assistant", "content": "a1"},
            {"role": "user", "content": [{"type": "text", "text": "u2"}, {"type": "image_url"}]},
            {"role": "tool", "content": "t1"},
        ]});
        let chat = Protocol::OpenaiChat;
        assert_eq!(
            turn_content(chat, &body, false, &roles(&["user", "tool"])).unwrap(),
            ["u2", "t1"]
        );
        assert_eq!(
            turn_content(chat, &body, false, &roles(&["user"])).unwrap(),
            Vec::<String>::new()
        );
        assert_eq!(
            turn_content(chat, &body, true, &roles(&["user"])).unwrap(),
            ["u1", "u2"]
        );
        assert_eq!(system_content(chat, &body).unwrap(), ["sys"]);
        assert_eq!(
            request_content(chat, &body).unwrap(),
            ["sys", "u1", "a1", "u2", "t1"]
        );
        assert!(turn_content(Protocol::Passthrough, &body, true, &roles(&["user"])).is_none());
        assert_eq!(
            request_content(Protocol::Passthrough, &body).unwrap(),
            Vec::<String>::new()
        );
    }

    #[test]
    fn each_protocol_has_its_system_prompt() {
        let anthropic = json!({"system": [{"type": "text", "text": "s"}], "messages": [{"role": "user", "content": "u"}]});
        assert_eq!(
            system_content(Protocol::AnthropicMessages, &anthropic).unwrap(),
            ["s"]
        );
        let responses = json!({"instructions": "i", "input": [{"role": "developer", "content": "d"}, "x", {"type": "function_call_output", "output": "o"}]});
        assert_eq!(
            system_content(Protocol::OpenaiResponses, &responses).unwrap(),
            ["i", "d"]
        );
        assert_eq!(
            turn_content(
                Protocol::OpenaiResponses,
                &responses,
                false,
                &roles(&["user", "tool"])
            )
            .unwrap(),
            ["x", "o"]
        );
        let bedrock = json!({"system": [{"text": "s"}], "messages": [{"role": "user", "content": [{"text": "u"}]}]});
        assert_eq!(
            system_content(Protocol::BedrockConverse, &bedrock).unwrap(),
            ["s"]
        );
        assert_eq!(
            turn_content(
                Protocol::BedrockConverse,
                &bedrock,
                false,
                &roles(&["user"])
            )
            .unwrap(),
            ["u"]
        );
        let emb = json!({"input": ["a", "b"]});
        assert_eq!(
            turn_content(Protocol::OpenaiEmbeddings, &emb, false, &roles(&["user"])).unwrap(),
            ["a", "b"]
        );
        assert_eq!(
            turn_content(Protocol::OpenaiEmbeddings, &emb, false, &roles(&["tool"])).unwrap(),
            Vec::<String>::new()
        );
    }

    #[test]
    fn refusals_look_like_each_protocol_s_answer() {
        let usage = empty_usage(Protocol::OpenaiChat);
        let v: Value = serde_json::from_str(&deny_response(
            Protocol::OpenaiChat,
            "no",
            Some("m"),
            &usage,
            false,
        ))
        .unwrap();
        assert_eq!(v["choices"][0]["message"]["content"], "no");
        assert_eq!(v["model"], "m");
        assert_eq!(v["usage"]["total_tokens"], 0);
        let s = deny_response(Protocol::OpenaiChat, "no", None, &usage, true);
        assert!(
            s.starts_with("data: {") && s.ends_with("\n\ndata: [DONE]"),
            "{s}"
        );
        let s = deny_response(
            Protocol::AnthropicMessages,
            "no",
            None,
            &empty_usage(Protocol::AnthropicMessages),
            true,
        );
        let kinds: Vec<String> = sse_decode(s.as_bytes())
            .into_iter()
            .map(|e| e.kind)
            .collect();
        assert_eq!(
            kinds,
            [
                "message_start",
                "content_block_start",
                "content_block_delta",
                "content_block_stop",
                "message_delta",
                "message_stop"
            ]
        );
        let v: Value = serde_json::from_str(&deny_response(
            Protocol::OpenaiEmbeddings,
            "no",
            None,
            &json!({}),
            false,
        ))
        .unwrap();
        assert_eq!(
            v,
            json!({"error": {"message": "no", "type": "content_policy_violation"}})
        );
        assert_eq!(
            deny_response(Protocol::Passthrough, "no", None, &json!({}), false),
            ""
        );
    }

    #[test]
    fn sse_round_trips_as_lua_writes_it() {
        let events = sse_decode(b"event: a\ndata: 1\ndata: 2\n\n: comment\n\ndata: x");
        assert_eq!(events.len(), 2);
        assert_eq!(events[0].kind, "a");
        assert_eq!(events[0].data, "1\n2");
        assert_eq!(events[1].kind, "message");
        assert_eq!(sse_encode(&events[0]), "event: a\ndata: 1\ndata: 2\n\n");
        assert_eq!(sse_encode(&events[1]), "data: x\n\n");
    }

    #[test]
    fn simple_requests_and_answers() {
        let mut opts = Map::new();
        opts.insert("model".into(), json!("m"));
        let r = simple_request(Protocol::OpenaiChat, Some("rewrite"), "body", &opts);
        assert_eq!(
            r,
            json!({"messages": [{"role": "system", "content": "rewrite"}, {"role": "user", "content": "body"}], "stream": false, "model": "m"})
        );
        let r = simple_request(Protocol::AnthropicMessages, Some("s"), "b", &Map::new());
        assert_eq!(
            r,
            json!({"messages": [{"role": "user", "content": "b"}], "stream": false, "max_tokens": 4096, "system": "s"})
        );
        assert_eq!(
            response_text(
                Protocol::OpenaiChat,
                &json!({"choices": [{"message": {"content": "a"}}, {"message": {"content": "b"}}]})
            )
            .as_deref(),
            Some("a b")
        );
        assert_eq!(response_text(Protocol::OpenaiChat, &json!({"x": 1})), None);
        assert_eq!(
            response_text(Protocol::AnthropicMessages, &json!({"content": []})),
            None
        );
        assert_eq!(response_text(Protocol::OpenaiResponses, &json!({"output": [{"type": "message", "content": [{"type": "output_text", "text": "r"}]}]})).as_deref(), Some("r"));
    }

    #[test]
    fn done_and_data_events() {
        let done = Event {
            kind: "message".into(),
            data: "[DONE]".into(),
            id: None,
            retry: None,
        };
        assert!(is_done_event(Protocol::OpenaiChat, &done));
        assert!(!is_data_event(Protocol::OpenaiChat, &done));
        assert_eq!(
            done_event(Protocol::OpenaiChat).as_deref(),
            Some("data: [DONE]")
        );
        let m =
            moderation_event(Protocol::OpenaiChat, "high", "no", Some("m"), &json!({})).unwrap();
        let v: Value = serde_json::from_str(&m.data).unwrap();
        assert_eq!(
            (v["risk_level"].as_str(), v["deny_message"].as_str()),
            (Some("high"), Some("no"))
        );
        assert!(
            moderation_event(Protocol::OpenaiResponses, "high", "", None, &json!({})).is_none()
        );
    }
}
