// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Protocol converters, as APISIX 3.21's `ai-protocols/converters` have
//! them: Anthropic messages clients on an OpenAI chat provider (request,
//! answer and stream), and OpenAI embeddings clients on Vertex AI's predict
//! API.

use crate::lua::cjson_encode;
use serde_json::{json, Map, Value};
use std::collections::HashMap;

/// Why a conversion failed.
#[derive(Debug, Clone, PartialEq)]
pub enum Error {
    /// A message for the client.
    Msg(String),
    /// A Lua runtime error in APISIX: the request ends with a 500 page.
    Crash,
}

fn msg(s: impl Into<String>) -> Error {
    Error::Msg(s.into())
}

/// Lua truthiness of a field (cjson's null is truthy).
fn truthy(v: Option<&Value>) -> bool {
    !matches!(v, None | Some(Value::Bool(false)))
}

/// Lua's `type(v) == "table"`.
fn table(v: Option<&Value>) -> bool {
    matches!(v, Some(Value::Object(_) | Value::Array(_)))
}

/// Lua's `#t`: the length of an array, 0 for an object.
fn len(v: Option<&Value>) -> usize {
    v.and_then(Value::as_array).map_or(0, Vec::len)
}

/// Lua's `ipairs`: the items of an array, nothing for an object.
fn items(v: Option<&Value>) -> &[Value] {
    v.and_then(Value::as_array).map_or(&[], Vec::as_slice)
}

fn string(v: Option<&Value>) -> Option<&str> {
    v.and_then(Value::as_str)
}

// ---------------------------------------------------------------------
// Anthropic messages -> OpenAI chat
// ---------------------------------------------------------------------

const BUILTIN_TOOL_PREFIXES: &[&str] = &[
    "computer_",
    "bash_",
    "text_editor_",
    "web_search",
    "code_execution_",
];
const TOOL_NAME_MAX: usize = 64;
const TOOL_NAME_HASH: usize = 8;

fn is_builtin_tool(tool: &Map<String, Value>) -> bool {
    string(tool.get("type")).is_some_and(|t| BUILTIN_TOOL_PREFIXES.iter().any(|p| t.starts_with(p)))
}

/// A tool name OpenAI accepts (`[a-zA-Z0-9_-]{1,64}`); renamed ones are
/// remembered to name them back in the answer.
fn openai_tool_name(name: &str, renamed: &mut HashMap<String, String>) -> String {
    let sanitized: String = name
        .bytes()
        .map(|b| {
            if b.is_ascii_alphanumeric() || b == b'_' || b == b'-' {
                b as char
            } else {
                '_'
            }
        })
        .collect();
    if sanitized == name && name.len() <= TOOL_NAME_MAX {
        return name.to_string();
    }
    let prefix: String = sanitized
        .chars()
        .take(TOOL_NAME_MAX - TOOL_NAME_HASH - 1)
        .collect();
    let hash = crate::cloud::sha256_hex(name.as_bytes());
    let new = format!("{prefix}_{}", &hash[..TOOL_NAME_HASH]);
    renamed.insert(new.clone(), name.to_string());
    new
}

fn stop_reason(finish: Option<&str>) -> &'static str {
    match finish {
        Some("length") => "max_tokens",
        Some("tool_calls" | "function_call") => "tool_use",
        _ => "end_turn",
    }
}

fn media_block(block: &Map<String, Value>) -> Option<Value> {
    let source = block.get("source").and_then(Value::as_object);
    let kind = string(block.get("type"));
    let data_url = |default: &str| -> Option<Value> {
        let s = source?;
        let data = string(s.get("data")).filter(|d| !d.is_empty())?;
        let media = string(s.get("media_type")).unwrap_or(default);
        Some(
            json!({"type": "image_url", "image_url": {"url": format!("data:{media};base64,{data}")}}),
        )
    };
    match (kind, source.and_then(|s| string(s.get("type")))) {
        (Some("image"), Some("base64")) => data_url("image/png"),
        (Some("image"), Some("url")) => {
            let url = string(source?.get("url")).filter(|u| !u.is_empty())?;
            Some(json!({"type": "image_url", "image_url": {"url": url}}))
        }
        (Some("document"), Some("base64")) => data_url("application/pdf"),
        _ => None,
    }
}

fn concat_text(parts: &[Value]) -> String {
    parts
        .iter()
        .filter(|p| string(p.get("type")) == Some("text"))
        .map(|p| string(p.get("text")).unwrap_or_default())
        .collect()
}

/// OpenAI's strict structured output: every object closed, every
/// property required.
fn strict_schema(schema: &mut Value) {
    let Value::Object(s) = schema else { return };
    if string(s.get("type")) == Some("object") && s.get("properties").is_some_and(Value::is_object)
    {
        s.insert("additionalProperties".into(), Value::Bool(false));
        let mut required: Vec<String> = Vec::new();
        if let Some(Value::Object(props)) = s.get_mut("properties") {
            for (name, prop) in props.iter_mut() {
                required.push(name.clone());
                strict_schema(prop);
            }
        }
        required.sort();
        s.insert("required".into(), json!(required));
    }
    if let Some(items) = s.get_mut("items") {
        strict_schema(items);
    }
    for key in ["anyOf", "oneOf", "allOf"] {
        if let Some(Value::Array(list)) = s.get_mut(key) {
            list.iter_mut().for_each(strict_schema);
        }
    }
    for key in ["$defs", "definitions"] {
        if let Some(Value::Object(defs)) = s.get_mut(key) {
            defs.values_mut().for_each(strict_schema);
        }
    }
}

fn tool_choice(tc: &Value) -> Option<Value> {
    match string(tc.get("type"))? {
        "auto" => Some(json!("auto")),
        "any" => Some(json!("required")),
        "none" => Some(json!("none")),
        "tool" => {
            let name = string(tc.get("name"))?;
            Some(json!({"type": "function", "function": {"name": name}}))
        }
        _ => None,
    }
}

fn reasoning_effort(thinking: &Value, output_config: Option<&Value>) -> Option<String> {
    let t = thinking.as_object()?;
    match string(t.get("type")) {
        Some("adaptive") => Some(
            output_config
                .and_then(|o| string(o.get("effort")))
                .filter(|e| !e.is_empty())
                .unwrap_or("medium")
                .to_string(),
        ),
        Some("enabled") => {
            let budget = t
                .get("budget_tokens")
                .and_then(Value::as_f64)
                .unwrap_or(0.0);
            Some(
                if budget >= 4096.0 {
                    "high"
                } else if budget >= 2048.0 {
                    "medium"
                } else if budget >= 1024.0 {
                    "low"
                } else {
                    "minimal"
                }
                .to_string(),
            )
        }
        _ => None,
    }
}

fn strip_billing_cch(text: &str) -> Option<String> {
    const PREFIX: &str = "x-anthropic-billing-header:";
    if text.len() < PREFIX.len() || !text[..PREFIX.len()].eq_ignore_ascii_case(PREFIX) {
        return Some(text.to_string());
    }
    let value = &text[PREFIX.len()..];
    let cch = regex_lite_cch(value);
    let trimmed = cch.trim_matches(|c| c == ';' || c == ' ');
    (!trimmed.is_empty()).then(|| format!("{PREFIX}{trimmed}"))
}

/// Removes ` ?cch=[^;]*;?` everywhere.
fn regex_lite_cch(s: &str) -> String {
    static RE: std::sync::OnceLock<regex::Regex> = std::sync::OnceLock::new();
    RE.get_or_init(|| regex::Regex::new(r" ?cch=[^;]*;?").unwrap())
        .replace_all(s, "")
        .into_owned()
}

fn system_message(system: &Value) -> Option<Value> {
    let text = match system {
        Value::String(s) => s.clone(),
        Value::Array(blocks) => blocks
            .iter()
            .filter(|b| string(b.get("type")) == Some("text"))
            .filter_map(|b| string(b.get("text")))
            .filter_map(strip_billing_cch)
            .collect(),
        _ => return None,
    };
    (!text.is_empty()).then(|| json!({"role": "system", "content": text}))
}

/// An Anthropic messages request as an OpenAI chat request, and the tool
/// names it had to change (OpenAI name -> Anthropic name).
pub fn anthropic_request(body: &Value) -> Result<(Value, HashMap<String, String>), Error> {
    let Value::Object(req) = body else {
        return Err(msg("request body must be a table"));
    };
    if len(req.get("messages")) == 0 {
        return Err(msg("missing messages"));
    }
    let mut out = Map::new();
    if let Some(Value::String(m)) = req.get("model") {
        out.insert("model".into(), json!(m));
    }
    if let Some(stream) = req.get("stream") {
        out.insert("stream".into(), stream.clone());
        if truthy(Some(stream)) {
            out.insert("stream_options".into(), json!({"include_usage": true}));
        }
    }
    if truthy(req.get("max_tokens")) {
        out.insert("max_completion_tokens".into(), req["max_tokens"].clone());
    }
    for k in ["temperature", "top_p"] {
        if truthy(req.get(k)) {
            out.insert(k.into(), req[k].clone());
        }
    }
    if table(req.get("stop_sequences")) {
        out.insert("stop".into(), req["stop_sequences"].clone());
    }
    if let Some(thinking) = req.get("thinking").filter(|t| truthy(Some(t))) {
        let config = req.get("output_config").filter(|o| table(Some(o)));
        if let Some(e) = reasoning_effort(thinking, config) {
            out.insert("reasoning_effort".into(), json!(e));
        }
    }
    if let Some(tc) = req.get("tool_choice").filter(|t| truthy(Some(t))) {
        if let Some(c) = tool_choice(tc) {
            out.insert("tool_choice".into(), c);
        }
        if tc.get("disable_parallel_tool_use") == Some(&Value::Bool(true)) {
            out.insert("parallel_tool_calls".into(), Value::Bool(false));
        }
    }
    let mut format = req.get("output_format");
    if !format.is_some_and(|f| {
        f.as_object().is_some_and(|o| !o.is_empty()) || f.as_array().is_some_and(|a| !a.is_empty())
    }) {
        if let Some(Value::Object(config)) = req.get("output_config") {
            format = config.get("format");
        }
    }
    if let Some(f) = format.filter(|f| table(Some(f))) {
        let schema = f.get("schema");
        let non_empty = match schema {
            Some(Value::Object(o)) => !o.is_empty(),
            Some(Value::Array(a)) => !a.is_empty(),
            _ => false,
        };
        if string(f.get("type")) == Some("json_schema") && non_empty {
            let mut schema = schema.cloned().unwrap_or_default();
            strict_schema(&mut schema);
            out.insert(
                "response_format".into(),
                json!({"type": "json_schema", "json_schema":
                    {"name": "structured_output", "schema": schema, "strict": true}}),
            );
        }
    }
    if let Some(user) = req.get("metadata").and_then(|m| string(m.get("user_id"))) {
        out.insert("user".into(), json!(user));
    }
    if let Some(Value::String(tier)) = req.get("service_tier") {
        out.insert("service_tier".into(), json!(tier));
    }

    let mut renamed = HashMap::new();
    if len(req.get("tools")) > 0 {
        let mut tools = Vec::new();
        let mut declared: HashMap<String, String> = HashMap::new();
        for tool in items(req.get("tools")) {
            let Value::Object(tool) = tool else { continue };
            if is_builtin_tool(tool) {
                continue;
            }
            let Some(name) = string(tool.get("name")).filter(|n| !n.is_empty()) else {
                continue;
            };
            let oai = openai_tool_name(name, &mut renamed);
            declared.insert(name.to_string(), oai.clone());
            let mut function = Map::new();
            function.insert("name".into(), json!(oai));
            if let Some(d) = tool.get("description") {
                function.insert("description".into(), d.clone());
            }
            if let Some(p) = tool.get("input_schema") {
                function.insert("parameters".into(), p.clone());
            }
            tools.push(json!({"type": "function", "function": function}));
        }
        if !tools.is_empty() {
            out.insert("tools".into(), Value::Array(tools));
        }
        if let Some(Value::Object(tc)) = out.get_mut("tool_choice") {
            if let Some(Value::Object(f)) = tc.get_mut("function") {
                if let Some(Value::String(n)) = f.get("name") {
                    if let Some(new) = declared.get(n) {
                        f.insert("name".into(), json!(new));
                    }
                }
            }
        }
    }

    let mut messages = Vec::new();
    if let Some(system) = req.get("system").filter(|s| truthy(Some(s))) {
        if let Some(m) = system_message(system) {
            messages.push(m);
        }
    }
    for (i, m) in items(req.get("messages")).iter().enumerate() {
        let i = i + 1;
        let (Value::Object(m), true) = (m, m.get("role").is_some_and(Value::is_string)) else {
            return Err(msg(format!("invalid message at index {i}")));
        };
        let role = m["role"].clone();
        let blocks = match m.get("content") {
            Some(Value::String(s)) => {
                messages.push(json!({"role": role, "content": s}));
                continue;
            }
            Some(c @ (Value::Array(_) | Value::Object(_))) => items(Some(c)),
            _ => return Err(msg(format!("invalid message content at index {i}"))),
        };
        let mut tool_calls = Vec::new();
        let mut results = Vec::new();
        let mut parts: Vec<Value> = Vec::new();
        for block in blocks {
            let Value::Object(b) = block else {
                log::warn!("ai-proxy: skipping a content block that is not an object");
                continue;
            };
            match string(b.get("type")) {
                Some("text") => {
                    if let Some(t) = string(b.get("text")) {
                        parts.push(json!({"type": "text", "text": t}));
                    }
                }
                Some("image" | "document") => parts.extend(media_block(b)),
                Some("tool_use") => {
                    if let (Some(id), Some(name)) = (string(b.get("id")), string(b.get("name"))) {
                        let input = match b.get("input") {
                            None | Some(Value::Bool(false)) => json!({}),
                            Some(v) => v.clone(),
                        };
                        tool_calls.push(json!({"id": id, "type": "function", "function": {
                            "name": openai_tool_name(name, &mut renamed),
                            "arguments": cjson_encode(&input)}}));
                    }
                }
                Some("tool_result") => {
                    if let Some(id) = string(b.get("tool_use_id")) {
                        let content = match b.get("content") {
                            Some(Value::String(s)) => json!(s),
                            Some(c @ (Value::Array(_) | Value::Object(_))) => {
                                let mut texts = String::new();
                                let mut sub_parts = Vec::new();
                                let mut media = false;
                                for sub in items(Some(c)) {
                                    let Value::Object(sb) = sub else { continue };
                                    match string(sb.get("type")) {
                                        Some("text") => {
                                            if let Some(t) = string(sb.get("text")) {
                                                texts.push_str(t);
                                                sub_parts.push(json!({"type": "text", "text": t}));
                                            }
                                        }
                                        Some("image" | "document") => {
                                            if let Some(p) = media_block(sb) {
                                                sub_parts.push(p);
                                                media = true;
                                            }
                                        }
                                        _ => {}
                                    }
                                }
                                if media {
                                    Value::Array(sub_parts)
                                } else {
                                    json!(texts)
                                }
                            }
                            _ => json!(""),
                        };
                        results
                            .push(json!({"role": "tool", "tool_call_id": id, "content": content}));
                    }
                }
                _ => {}
            }
        }
        if !results.is_empty() {
            messages.extend(results);
            if !parts.is_empty() {
                messages.push(json!({"role": role, "content": parts}));
            }
            continue;
        }
        let mut new = Map::new();
        new.insert("role".into(), role.clone());
        if !tool_calls.is_empty() {
            new.insert("tool_calls".into(), Value::Array(tool_calls));
            let text = concat_text(&parts);
            if !text.is_empty() {
                new.insert("content".into(), json!(text));
            }
        } else if parts.is_empty() {
            new.insert("content".into(), json!(""));
        } else if role == "assistant" {
            new.insert("content".into(), json!(concat_text(&parts)));
        } else {
            new.insert("content".into(), Value::Array(parts));
        }
        messages.push(Value::Object(new));
    }
    out.insert("messages".into(), Value::Array(messages));
    if !out.contains_key("tools") {
        out.remove("tool_choice");
        out.remove("parallel_tool_calls");
    }
    Ok((Value::Object(out), renamed))
}

/// `openai-chat.cache_read_tokens`.
pub fn cache_read_tokens(u: &Value) -> u64 {
    let details = u.get("prompt_tokens_details").filter(|d| d.is_object());
    details
        .and_then(|d| d.get("cached_tokens"))
        .and_then(Value::as_f64)
        .or_else(|| u.get("prompt_cache_hit_tokens").and_then(Value::as_f64))
        .map_or(0, |v| v.max(0.0) as u64)
}

/// `openai-chat.cache_creation_tokens`.
pub fn cache_creation_tokens(u: &Value) -> u64 {
    let positive = |v: Option<&Value>| v.and_then(Value::as_f64).filter(|n| *n > 0.0);
    if let Some(v) = positive(u.get("cache_creation_input_tokens")) {
        return v as u64;
    }
    let details = u.get("prompt_tokens_details").filter(|d| d.is_object());
    for key in [
        "cache_creation_tokens",
        "cache_write_tokens",
        "cache_creation_input_tokens",
    ] {
        if let Some(v) = positive(details.and_then(|d| d.get(key))) {
            return v as u64;
        }
    }
    0
}

/// An OpenAI usage as Anthropic's; `force_read` writes the cache read
/// count even when it is 0.
fn anthropic_usage(u: &Value, force_read: bool) -> Value {
    let prompt = u
        .get("prompt_tokens")
        .and_then(Value::as_f64)
        .unwrap_or(0.0);
    let cached = cache_read_tokens(u);
    let creation = cache_creation_tokens(u);
    let mut out = Map::new();
    out.insert(
        "input_tokens".into(),
        json!((prompt - cached as f64 - creation as f64).max(0.0) as u64),
    );
    out.insert(
        "output_tokens".into(),
        u.get("completion_tokens").cloned().unwrap_or(json!(0)),
    );
    if force_read || cached > 0 {
        out.insert("cache_read_input_tokens".into(), json!(cached));
    }
    if creation > 0 {
        out.insert("cache_creation_input_tokens".into(), json!(creation));
    }
    Value::Object(out)
}

/// An OpenAI chat answer as an Anthropic messages answer.
pub fn anthropic_response(
    body: &Value,
    model: &str,
    renamed: &HashMap<String, String>,
) -> Result<Value, Error> {
    let Value::Object(res) = body else {
        return Err(msg("response body must be a table"));
    };
    if let Some(err) = res.get("error").filter(|e| truthy(Some(e))) {
        let kind = match err {
            Value::Object(o) => o
                .get("type")
                .filter(|t| truthy(Some(t)))
                .or_else(|| o.get("code").filter(|c| truthy(Some(c))))
                .cloned()
                .unwrap_or(json!("api_error")),
            _ => json!("api_error"),
        };
        let message = match err {
            Value::Object(o) => string(o.get("message")).unwrap_or_default(),
            Value::String(s) => s,
            _ => "",
        };
        return Ok(json!({"type": "error", "error": {"type": kind, "message": message}}));
    }
    let Some(choice) = res.get("choices").and_then(|c| c.get(0)) else {
        return Err(msg("no choices in response"));
    };
    let message = choice.get("message").filter(|m| truthy(Some(m)));
    let mut content = Vec::new();
    if let Some(m) = message {
        let reasoning = m
            .get("reasoning_content")
            .filter(|r| truthy(Some(r)))
            .or_else(|| m.get("reasoning"));
        if let Some(r) = string(reasoning).filter(|r| !r.is_empty()) {
            content.push(json!({"type": "thinking", "thinking": r, "signature": ""}));
        }
        if let Some(t) = string(m.get("content")).filter(|t| !t.is_empty()) {
            content.push(json!({"type": "text", "text": t}));
        }
        for tc in items(m.get("tool_calls")) {
            let function = tc.get("function");
            let input = match string(function.and_then(|f| f.get("arguments"))) {
                Some(args) => match crate::lua::cjson_decode(args.as_bytes()) {
                    Some(v @ (Value::Object(_) | Value::Array(_))) => v,
                    _ => {
                        log::warn!("ai-proxy: tool call arguments are not a JSON object");
                        json!({})
                    }
                },
                None => json!({}),
            };
            let mut name = string(function.and_then(|f| f.get("name")))
                .unwrap_or_default()
                .to_string();
            if let Some(original) = renamed.get(&name) {
                name = original.clone();
            }
            let id = tc
                .get("id")
                .filter(|i| truthy(Some(i)))
                .cloned()
                .unwrap_or(json!(""));
            content.push(json!({"type": "tool_use", "id": id, "name": name, "input": input}));
        }
    }
    if content.is_empty() {
        content.push(json!({"type": "text", "text": ""}));
    }
    let usage = match res.get("usage").filter(|u| truthy(Some(u))) {
        Some(u) => {
            let details = u
                .get("prompt_tokens_details")
                .is_some_and(|d| d.is_object());
            anthropic_usage(u, details)
        }
        None => json!({"input_tokens": 0, "output_tokens": 0}),
    };
    let mut out = Map::new();
    if let Some(id) = res.get("id") {
        out.insert("id".into(), id.clone());
    }
    out.insert("type".into(), json!("message"));
    out.insert("role".into(), json!("assistant"));
    out.insert("model".into(), json!(model));
    out.insert("content".into(), Value::Array(content));
    out.insert(
        "stop_reason".into(),
        json!(stop_reason(string(choice.get("finish_reason")))),
    );
    out.insert("usage".into(), usage);
    Ok(Value::Object(out))
}

/// One SSE event, encoded as APISIX's `sse.encode` writes it.
fn sse(kind: &str, data: &Value) -> String {
    let data = cjson_encode(data);
    let mut out = String::new();
    if kind != "message" {
        out.push_str(&format!("event: {kind}\n"));
    }
    for line in data.split('\n') {
        out.push_str(&format!("data: {line}\n"));
    }
    out.push('\n');
    out
}

/// What an OpenAI chat stream event is, for the converter.
pub enum Parsed<'a> {
    Data(&'a Value),
    Done,
}

/// Turns an OpenAI chat stream into an Anthropic messages stream.
#[derive(Debug, Default)]
pub struct AnthropicStream {
    started: bool,
    done: bool,
    pending: Option<Map<String, Value>>,
    next_index: u64,
    open: Option<u64>,
    open_kind: Option<&'static str>,
    tools: HashMap<String, u64>,
    pub renamed: HashMap<String, String>,
}

impl AnthropicStream {
    pub fn new(renamed: HashMap<String, String>) -> Self {
        AnthropicStream {
            renamed,
            ..Default::default()
        }
    }

    fn stop_open(&mut self, out: &mut String) {
        if let Some(i) = self.open {
            out.push_str(&sse(
                "content_block_stop",
                &json!({"type": "content_block_stop", "index": i}),
            ));
        }
    }

    fn start_block(&mut self, out: &mut String, kind: &'static str, block: Value) -> u64 {
        self.stop_open(out);
        let idx = self.next_index;
        self.next_index += 1;
        self.open = Some(idx);
        self.open_kind = Some(kind);
        out.push_str(&sse(
            "content_block_start",
            &json!({"type": "content_block_start", "index": idx, "content_block": block}),
        ));
        idx
    }

    fn delta(out: &mut String, idx: u64, delta: Value) {
        out.push_str(&sse(
            "content_block_delta",
            &json!({"type": "content_block_delta", "index": idx, "delta": delta}),
        ));
    }

    fn finish_pending(&mut self, out: &mut String, usage: Option<&Value>) {
        if let Some(mut delta) = self.pending.take() {
            if let Some(u) = usage.filter(|u| u.is_object()) {
                delta
                    .entry("usage")
                    .or_insert_with(|| anthropic_usage(u, false));
            }
            out.push_str(&sse("message_delta", &Value::Object(delta)));
            out.push_str(&sse("message_stop", &json!({"type": "message_stop"})));
        }
    }

    /// The Anthropic events for one OpenAI event.
    pub fn convert(&mut self, parsed: Parsed) -> String {
        let mut out = String::new();
        let chunk = match parsed {
            Parsed::Done => {
                if self.pending.is_some() {
                    self.finish_pending(&mut out, None);
                } else if !self.done && self.started {
                    self.stop_open(&mut out);
                    self.open = None;
                    out.push_str(&sse(
                        "message_delta",
                        &json!({"type": "message_delta", "delta": {"stop_reason": "end_turn"},
                            "usage": {"input_tokens": 0, "output_tokens": 0}}),
                    ));
                    out.push_str(&sse("message_stop", &json!({"type": "message_stop"})));
                    self.done = true;
                }
                return out;
            }
            Parsed::Data(v) => v,
        };
        if !chunk.is_object() {
            return out;
        }
        if self.done {
            self.finish_pending(&mut out, chunk.get("usage"));
            return out;
        }
        if !self.started {
            let mut message = Map::new();
            if let Some(id) = chunk.get("id") {
                message.insert("id".into(), id.clone());
            }
            message.insert("type".into(), json!("message"));
            message.insert("role".into(), json!("assistant"));
            if let Some(m) = chunk.get("model") {
                message.insert("model".into(), m.clone());
            }
            message.insert("content".into(), json!([]));
            message.insert(
                "usage".into(),
                json!({"input_tokens": 0, "output_tokens": 0}),
            );
            out.push_str(&sse(
                "message_start",
                &json!({"type": "message_start", "message": message}),
            ));
            self.started = true;
        }
        let choice = chunk.get("choices").and_then(|c| c.get(0));
        let finish = choice
            .and_then(|c| string(c.get("finish_reason")))
            .map(str::trim)
            .filter(|f| !f.is_empty() && *f != "null")
            .map(str::to_string);
        let delta = choice
            .and_then(|c| c.get("delta"))
            .filter(|d| truthy(Some(d)));
        if let Some(d) = delta {
            let reasoning = d
                .get("reasoning_content")
                .filter(|r| truthy(Some(r)))
                .or_else(|| d.get("reasoning"));
            if let Some(r) = string(reasoning).filter(|r| !r.is_empty()) {
                let idx = match (self.open_kind, self.open) {
                    (Some("thinking"), Some(i)) => i,
                    _ => self.start_block(
                        &mut out,
                        "thinking",
                        json!({"type": "thinking", "thinking": ""}),
                    ),
                };
                Self::delta(
                    &mut out,
                    idx,
                    json!({"type": "thinking_delta", "thinking": r}),
                );
            }
            if let Some(t) = string(d.get("content")).filter(|t| !t.is_empty()) {
                let idx = match (self.open_kind, self.open) {
                    (Some("text"), Some(i)) => i,
                    _ => self.start_block(&mut out, "text", json!({"type": "text", "text": ""})),
                };
                Self::delta(&mut out, idx, json!({"type": "text_delta", "text": t}));
            }
            for tc in items(d.get("tool_calls")) {
                let Some(key) = tc
                    .get("index")
                    .filter(|i| !i.is_null())
                    .map(|i| i.to_string())
                else {
                    continue;
                };
                let function = tc.get("function");
                let idx = match self.tools.get(&key) {
                    Some(i) => *i,
                    None => {
                        let mut name = string(function.and_then(|f| f.get("name")))
                            .unwrap_or_default()
                            .to_string();
                        if let Some(original) = self.renamed.get(&name) {
                            name = original.clone();
                        }
                        let id = tc
                            .get("id")
                            .filter(|i| truthy(Some(i)))
                            .cloned()
                            .unwrap_or(json!(""));
                        let i = self.start_block(
                            &mut out,
                            "tool_use",
                            json!({"type": "tool_use", "id": id, "name": name, "input": {}}),
                        );
                        self.tools.insert(key, i);
                        i
                    }
                };
                if let Some(args) =
                    string(function.and_then(|f| f.get("arguments"))).filter(|a| !a.is_empty())
                {
                    Self::delta(
                        &mut out,
                        idx,
                        json!({"type": "input_json_delta", "partial_json": args}),
                    );
                }
            }
        }
        if let Some(f) = finish {
            if self.open.is_some() {
                self.stop_open(&mut out);
                self.open = None;
                self.open_kind = None;
            }
            let mut delta = Map::new();
            delta.insert("type".into(), json!("message_delta"));
            delta.insert(
                "delta".into(),
                json!({"stop_reason": stop_reason(Some(&f))}),
            );
            if let Some(u) = chunk.get("usage").filter(|u| u.is_object()) {
                delta.insert("usage".into(), anthropic_usage(u, false));
            }
            self.pending = Some(delta);
            self.done = true;
        }
        out
    }
}

/// `convert_headers`: an Anthropic key becomes a bearer token unless one is
/// set, and Anthropic's and the SDK's own headers are not sent on.
pub fn openai_headers(headers: &mut Vec<(String, String)>) {
    let key = headers
        .iter()
        .find(|(k, v)| k == "x-api-key" && !v.is_empty())
        .map(|(_, v)| v.clone());
    if let Some(key) = key {
        if !headers.iter().any(|(k, _)| k == "authorization") {
            headers.push(("authorization".into(), format!("Bearer {key}")));
        }
        headers.retain(|(k, _)| k != "x-api-key");
    }
    headers.retain(|(k, _)| !k.starts_with("anthropic-") && !k.starts_with("x-stainless-"));
}

// ---------------------------------------------------------------------
// OpenAI embeddings -> Vertex AI predict
// ---------------------------------------------------------------------

/// An OpenAI embeddings request as a Vertex AI predict request.
pub fn vertex_request(body: &Value) -> Result<Value, Error> {
    let texts: Vec<String> = match body.get("input") {
        None => return Err(msg("`input` is required for embeddings")),
        Some(Value::String(s)) => vec![s.clone()],
        Some(Value::Array(items)) => {
            let mut out = Vec::new();
            for (i, v) in items.iter().enumerate() {
                match v {
                    Value::String(s) => out.push(s.clone()),
                    Value::Array(parts) => {
                        let mut words = Vec::new();
                        for p in parts {
                            match p {
                                Value::String(s) => words.push(s.clone()),
                                Value::Number(n) => words
                                    .push(crate::lua::lua_number(n.as_f64().unwrap_or_default())),
                                // table.concat of a table or a boolean is a Lua error
                                _ => return Err(Error::Crash),
                            }
                        }
                        out.push(words.join(" "));
                    }
                    Value::Object(_) => out.push(String::new()),
                    _ => return Err(msg(format!("unsupported input type at index {}", i + 1))),
                }
            }
            out
        }
        Some(Value::Object(_)) => Vec::new(),
        Some(_) => return Err(msg("`input` must be string or array")),
    };
    if texts.is_empty() {
        // a new empty Lua table is written `{}`
        return Ok(json!({"instances": {}}));
    }
    let instances: Vec<Value> = texts.into_iter().map(|t| json!({"content": t})).collect();
    Ok(json!({ "instances": instances }))
}

/// A Vertex AI predict answer as an OpenAI embeddings answer.
pub fn vertex_response(body: &Value, request_model: Option<&str>) -> Result<Value, Error> {
    if !body.is_object() {
        return Err(msg("empty vertex response"));
    }
    let Some(predictions) = body.get("predictions").filter(|p| table(Some(p))) else {
        return Err(msg("vertex response missing predictions"));
    };
    let mut data = Vec::new();
    let mut total = 0.0;
    for (i, pred) in items(Some(predictions)).iter().enumerate() {
        if !pred.is_object() {
            return Err(Error::Crash);
        }
        let emb = pred.get("embeddings").filter(|e| truthy(Some(e)));
        let values = emb.and_then(|e| e.get("values")).filter(|v| table(Some(v)));
        let Some(values) = values else {
            return Err(msg(format!("invalid embedding at index {}", i + 1)));
        };
        if let Some(n) = emb
            .and_then(|e| e.get("statistics"))
            .and_then(|s| s.get("token_count"))
            .and_then(Value::as_f64)
        {
            total += n;
        }
        data.push(json!({"object": "embedding", "index": i, "embedding": values}));
    }
    let total = if total.fract() == 0.0 && total >= 0.0 {
        json!(total as u64)
    } else {
        json!(total)
    };
    Ok(json!({
        "object": "list",
        "data": if data.is_empty() { json!({}) } else { Value::Array(data) },
        "model": request_model.unwrap_or(""),
        "usage": {"prompt_tokens": total, "total_tokens": total},
    }))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn convert(body: Value) -> Value {
        anthropic_request(&body).unwrap().0
    }

    #[test]
    fn request_fields_map_to_openai() {
        let out = convert(json!({
            "model": "claude", "max_tokens": 100, "temperature": 0.5, "top_p": 0.9,
            "stream": true, "stop_sequences": ["END"], "metadata": {"user_id": "u1"},
            "service_tier": "auto", "system": "be brief",
            "messages": [{"role": "user", "content": "hi"}]}));
        assert_eq!(
            out,
            json!({"model": "claude", "max_completion_tokens": 100, "temperature": 0.5,
                "top_p": 0.9, "stream": true, "stream_options": {"include_usage": true},
                "stop": ["END"], "user": "u1", "service_tier": "auto",
                "messages": [{"role": "system", "content": "be brief"},
                             {"role": "user", "content": "hi"}]})
        );
        assert_eq!(
            anthropic_request(&json!({"messages": []})).unwrap_err(),
            msg("missing messages")
        );
        assert_eq!(
            anthropic_request(&json!({"messages": [{"content": "x"}]})).unwrap_err(),
            msg("invalid message at index 1")
        );
        assert_eq!(
            anthropic_request(&json!({"messages": [{"role": "user", "content": 3}]})).unwrap_err(),
            msg("invalid message content at index 1")
        );
    }

    #[test]
    fn system_blocks_drop_the_billing_cch() {
        let out = convert(json!({"system": [
            {"type": "text", "text": "x-anthropic-billing-header: cc_version=1; cch=abc;"},
            {"type": "text", "text": "Rules."}],
            "messages": [{"role": "user", "content": "hi"}]}));
        assert_eq!(
            out["messages"][0],
            json!({"role": "system", "content": "x-anthropic-billing-header:cc_version=1Rules."})
        );
        let out = convert(
            json!({"system": [{"type": "text", "text": "X-Anthropic-Billing-Header: cch=1"}],
            "messages": [{"role": "user", "content": "hi"}]}),
        );
        assert_eq!(out["messages"].as_array().unwrap().len(), 1);
    }

    #[test]
    fn tools_choices_and_tool_turns() {
        let long = "a".repeat(70);
        let (out, renamed) = anthropic_request(&json!({
            "tools": [
                {"name": "get.weather", "description": "w", "input_schema": {"type": "object"}},
                {"type": "web_search_20250305", "name": "web_search"},
                {"name": long},
                {"name": ""}],
            "tool_choice": {"type": "tool", "name": "get.weather", "disable_parallel_tool_use": true},
            "messages": [
                {"role": "user", "content": [{"type": "text", "text": "weather?"},
                    {"type": "image", "source": {"type": "base64", "media_type": "image/jpeg", "data": "AAA"}}]},
                {"role": "assistant", "content": [{"type": "text", "text": "checking"},
                    {"type": "tool_use", "id": "t1", "name": "get.weather", "input": {"city": "Rio"}}]},
                {"role": "user", "content": [
                    {"type": "tool_result", "tool_use_id": "t1", "content": [{"type": "text", "text": "sunny"}]},
                    {"type": "text", "text": "thanks"}]}]}))
        .unwrap();
        let hashed = format!(
            "get_weather_{}",
            &crate::cloud::sha256_hex(b"get.weather")[..8]
        );
        let long_new = format!(
            "{}_{}",
            "a".repeat(55),
            &crate::cloud::sha256_hex(long.as_bytes())[..8]
        );
        assert_eq!(
            renamed.get(&hashed).map(String::as_str),
            Some("get.weather")
        );
        assert_eq!(
            out["tools"],
            json!([
                {"type": "function", "function": {"name": hashed, "description": "w", "parameters": {"type": "object"}}},
                {"type": "function", "function": {"name": long_new}}])
        );
        assert_eq!(
            out["tool_choice"],
            json!({"type": "function", "function": {"name": hashed}})
        );
        assert_eq!(out["parallel_tool_calls"], json!(false));
        assert_eq!(
            out["messages"],
            json!([
                {"role": "user", "content": [{"type": "text", "text": "weather?"},
                    {"type": "image_url", "image_url": {"url": "data:image/jpeg;base64,AAA"}}]},
                {"role": "assistant", "content": "checking", "tool_calls": [{"id": "t1", "type": "function",
                    "function": {"name": hashed, "arguments": "{\"city\":\"Rio\"}"}}]},
                {"role": "tool", "tool_call_id": "t1", "content": "sunny"},
                {"role": "user", "content": [{"type": "text", "text": "thanks"}]}])
        );
        // no tools: no tool choice
        let out = convert(
            json!({"tool_choice": {"type": "any"}, "messages": [{"role": "user", "content": "x"}]}),
        );
        assert!(out.get("tool_choice").is_none());
    }

    #[test]
    fn thinking_and_structured_output() {
        let out = convert(
            json!({"thinking": {"type": "enabled", "budget_tokens": 2048},
            "output_format": {"type": "json_schema", "schema": {"type": "object",
                "properties": {"b": {"type": "string"}, "a": {"type": "object", "properties": {"x": {}}}}}},
            "messages": [{"role": "user", "content": "x"}]}),
        );
        assert_eq!(out["reasoning_effort"], json!("medium"));
        assert_eq!(
            out["response_format"],
            json!({"type": "json_schema", "json_schema": {"name": "structured_output", "strict": true,
                "schema": {"type": "object", "additionalProperties": false, "required": ["a", "b"],
                    "properties": {"b": {"type": "string"}, "a": {"type": "object",
                        "additionalProperties": false, "required": ["x"], "properties": {"x": {}}}}}}})
        );
        let adaptive = |cfg: Value| {
            convert(
                json!({"thinking": {"type": "adaptive"}, "output_config": cfg,
                "messages": [{"role": "user", "content": "x"}]}),
            )["reasoning_effort"]
                .clone()
        };
        assert_eq!(adaptive(json!({})), json!("medium"));
        assert_eq!(adaptive(json!({"effort": "high"})), json!("high"));
        assert_eq!(adaptive(json!({"effort": "max"})), json!("max"));
    }

    #[test]
    fn answers_convert_back() {
        let renamed = HashMap::from([("get_x".to_string(), "get.x".to_string())]);
        let out = anthropic_response(
            &json!({"id": "c1", "choices": [{"finish_reason": "tool_calls", "message": {
                "content": "ok", "reasoning_content": "hmm",
                "tool_calls": [{"id": "t1", "function": {"name": "get_x", "arguments": "{\"a\":1}"}},
                               {"function": {"name": "y", "arguments": "nope"}}]}}],
                "usage": {"prompt_tokens": 10, "completion_tokens": 5,
                          "prompt_tokens_details": {"cached_tokens": 4}}}),
            "m",
            &renamed,
        )
        .unwrap();
        assert_eq!(
            out,
            json!({"id": "c1", "type": "message", "role": "assistant", "model": "m",
                "content": [{"type": "thinking", "thinking": "hmm", "signature": ""},
                            {"type": "text", "text": "ok"},
                            {"type": "tool_use", "id": "t1", "name": "get.x", "input": {"a": 1}},
                            {"type": "tool_use", "id": "", "name": "y", "input": {}}],
                "stop_reason": "tool_use",
                "usage": {"input_tokens": 6, "output_tokens": 5, "cache_read_input_tokens": 4}})
        );
        assert_eq!(
            anthropic_response(
                &json!({"error": {"code": "bad", "message": "no"}}),
                "m",
                &renamed
            )
            .unwrap(),
            json!({"type": "error", "error": {"type": "bad", "message": "no"}})
        );
        assert_eq!(
            anthropic_response(&json!({"choices": []}), "m", &renamed).unwrap_err(),
            msg("no choices in response")
        );
        let empty = anthropic_response(&json!({"choices": [{}]}), "m", &renamed).unwrap();
        assert_eq!(empty["content"], json!([{"type": "text", "text": ""}]));
        assert_eq!(
            empty["usage"],
            json!({"input_tokens": 0, "output_tokens": 0})
        );
    }

    fn events(s: &str) -> Vec<(String, Value)> {
        crate::plugins::ai::sse::parse(s.as_bytes())
            .into_iter()
            .map(|e| (e.kind, serde_json::from_str(&e.data).unwrap()))
            .collect()
    }

    #[test]
    fn streams_convert_event_by_event() {
        let mut s = AnthropicStream::new(HashMap::new());
        let mut out = String::new();
        for chunk in [
            json!({"id": "c1", "model": "gpt", "choices": [{"delta": {"role": "assistant", "content": ""}}]}),
            json!({"choices": [{"delta": {"content": "Hel"}}]}),
            json!({"choices": [{"delta": {"content": "lo"}}]}),
            json!({"choices": [{"delta": {"tool_calls": [{"index": 0, "id": "t1",
                "function": {"name": "f", "arguments": "{\"a\""}}]}}]}),
            json!({"choices": [{"delta": {"tool_calls": [{"index": 0, "function": {"arguments": ":1}"}}]}}]}),
            json!({"choices": [{"delta": {}, "finish_reason": "tool_calls"}]}),
            json!({"choices": [], "usage": {"prompt_tokens": 7, "completion_tokens": 3}}),
        ] {
            out.push_str(&s.convert(Parsed::Data(&chunk)));
        }
        out.push_str(&s.convert(Parsed::Done));
        let ev = events(&out);
        let kinds: Vec<&str> = ev.iter().map(|(k, _)| k.as_str()).collect();
        assert_eq!(
            kinds,
            [
                "message_start",
                "content_block_start",
                "content_block_delta",
                "content_block_delta",
                "content_block_stop",
                "content_block_start",
                "content_block_delta",
                "content_block_delta",
                "content_block_stop",
                "message_delta",
                "message_stop"
            ]
        );
        assert_eq!(
            ev[0].1,
            json!({"type": "message_start", "message": {"id": "c1", "type": "message", "role": "assistant",
                "model": "gpt", "content": [], "usage": {"input_tokens": 0, "output_tokens": 0}}})
        );
        assert_eq!(
            ev[3].1["delta"],
            json!({"type": "text_delta", "text": "lo"})
        );
        assert_eq!(
            ev[5].1,
            json!({"type": "content_block_start", "index": 1, "content_block":
                {"type": "tool_use", "id": "t1", "name": "f", "input": {}}})
        );
        assert_eq!(
            ev[9].1,
            json!({"type": "message_delta", "delta": {"stop_reason": "tool_use"},
                "usage": {"input_tokens": 7, "output_tokens": 3}})
        );
        assert!(out.starts_with("event: message_start\ndata: {"));
    }

    #[test]
    fn a_stream_without_finish_reason_ends_at_done() {
        let mut s = AnthropicStream::new(HashMap::new());
        let mut out = s.convert(Parsed::Data(
            &json!({"choices": [{"delta": {"content": "x"}}]}),
        ));
        out.push_str(&s.convert(Parsed::Done));
        let ev = events(&out);
        assert_eq!(ev.last().unwrap().0, "message_stop");
        assert_eq!(
            ev[ev.len() - 2].1,
            json!({"type": "message_delta", "delta": {"stop_reason": "end_turn"},
                "usage": {"input_tokens": 0, "output_tokens": 0}})
        );
        // nothing before: nothing after
        assert_eq!(AnthropicStream::default().convert(Parsed::Done), "");
    }

    #[test]
    fn headers_lose_the_anthropic_key() {
        let mut h = vec![
            ("x-api-key".to_string(), "k".to_string()),
            ("anthropic-version".to_string(), "2023".to_string()),
            ("x-stainless-os".to_string(), "Linux".to_string()),
            ("accept".to_string(), "*/*".to_string()),
        ];
        openai_headers(&mut h);
        assert_eq!(
            h,
            [
                ("accept".to_string(), "*/*".to_string()),
                ("authorization".to_string(), "Bearer k".to_string())
            ]
        );
    }

    #[test]
    fn embeddings_on_vertex() {
        assert_eq!(
            vertex_request(&json!({"input": ["a", ["b", 1, 2.5]]})).unwrap(),
            json!({"instances": [{"content": "a"}, {"content": "b 1 2.5"}]})
        );
        assert_eq!(
            vertex_request(&json!({"input": "x"})).unwrap(),
            json!({"instances": [{"content": "x"}]})
        );
        assert_eq!(
            vertex_request(&json!({})).unwrap_err(),
            msg("`input` is required for embeddings")
        );
        assert_eq!(
            vertex_request(&json!({"input": [true]})).unwrap_err(),
            msg("unsupported input type at index 1")
        );
        assert_eq!(
            vertex_request(&json!({"input": [[{}]]})).unwrap_err(),
            Error::Crash
        );
        let out = vertex_response(
            &json!({"predictions": [
                {"embeddings": {"values": [0.1, 0.2], "statistics": {"token_count": 3}}},
                {"embeddings": {"values": [0.3], "statistics": {"token_count": 2}}}]}),
            Some("text-embedding-005"),
        )
        .unwrap();
        assert_eq!(
            out,
            json!({"object": "list", "model": "text-embedding-005",
                "data": [{"object": "embedding", "index": 0, "embedding": [0.1, 0.2]},
                         {"object": "embedding", "index": 1, "embedding": [0.3]}],
                "usage": {"prompt_tokens": 5, "total_tokens": 5}})
        );
        // Without a model in the client body the request model is the
        // empty nginx variable, never the converter's "unknown" fallback.
        let out = vertex_response(&json!({"predictions": []}), None).unwrap();
        assert_eq!(out["model"], json!(""));
        assert_eq!(
            vertex_response(&json!({"predictions": [{}]}), None).unwrap_err(),
            msg("invalid embedding at index 1")
        );
    }
}
