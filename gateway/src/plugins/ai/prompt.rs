// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The prompt plugins, as APISIX 3.21's:
//!
//! - `ai-prompt-template` (rewrite) replaces the body with a configured
//!   template filled from the client's fields;
//! - `ai-prompt-decorator` (rewrite) adds messages before and after the
//!   client's;
//! - `ai-prompt-guard` (access) refuses prompts that match deny patterns
//!   or miss the allow patterns.
//!
//! Templates use lua-resty-template's syntax for values only: `{{path}}`
//! (HTML-escaped), `{*path*}` (raw), `{* _escape_json(path) *}`,
//! `{* _escape_xml(path) *}`, `{# comments #}` and `{-raw-}...{-raw-}`.
//! Lua code blocks (`{% %}`) and includes are refused when configured.

use super::{detect, Protocol};
use crate::lua::{cjson_decode, cjson_encode, lua_number};
use crate::plugins::{
    invalid, BuildError, Consumers, Outcome, Phase, Plugin, PluginCtx, Reply, RequestBody,
    RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{json, Map, Value};

pub const GUARD: &str = "ai-prompt-guard";
pub const DECORATOR: &str = "ai-prompt-decorator";
pub const TEMPLATE: &str = "ai-prompt-template";

fn max_body() -> usize {
    super::DEFAULT_MAX_BODY
}

/// Replaces the request body for the plugins after and the upstream.
pub(crate) fn replace_body(ctx: &mut PluginCtx, data: bytes::Bytes) {
    ctx.request_body = Some(RequestBody {
        declared: Some(data.len() as u64),
        complete: true,
        data: data.clone(),
    });
    ctx.upstream_body = Some(data);
}

/// The body decoded, with the decorator's and template's answers.
fn body_table(ctx: &PluginCtx, max: usize) -> Result<Value, Reply> {
    super::json_body(ctx, max, 400).map(|(v, _)| v)
}

/// The text parts of a message's `content` (a string, or parts of type
/// `text`).
fn message_texts(message: &Value, typed: bool) -> Vec<String> {
    match message.get("content") {
        Some(Value::String(s)) => vec![s.clone()],
        Some(Value::Array(parts)) => parts
            .iter()
            .filter(|p| !typed || p.get("type").and_then(Value::as_str) == Some("text"))
            .filter_map(|p| p.get("text")?.as_str().map(str::to_string))
            .collect(),
        _ => Vec::new(),
    }
}

/// A message as the guard reads it: role and text.
#[derive(Debug, PartialEq)]
pub(crate) struct Message {
    pub role: Option<String>,
    pub content: String,
}

fn role(v: &Value) -> Option<String> {
    v.get("role").and_then(Value::as_str).map(str::to_string)
}

/// `protocols.get_messages`: each protocol's messages with their text.
pub(crate) fn messages(protocol: Protocol, body: &Value) -> Vec<Message> {
    let mut out = Vec::new();
    let push = |out: &mut Vec<Message>, role: Option<String>, texts: Vec<String>| {
        if !texts.is_empty() {
            out.push(Message {
                role,
                content: texts.join(" "),
            });
        }
    };
    let array = |k: &str| {
        body.get(k)
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default()
    };
    match protocol {
        Protocol::OpenaiChat | Protocol::AnthropicMessages => {
            if protocol == Protocol::AnthropicMessages {
                if let Some(s) = body.get("system").and_then(Value::as_str) {
                    push(&mut out, Some("system".into()), vec![s.into()]);
                }
            }
            for m in array("messages") {
                push(&mut out, role(&m), message_texts(&m, true));
            }
        }
        Protocol::OpenaiEmbeddings => match body.get("input") {
            Some(Value::String(s)) => push(&mut out, Some("user".into()), vec![s.clone()]),
            Some(Value::Array(items)) => {
                for s in items.iter().filter_map(Value::as_str) {
                    push(&mut out, Some("user".into()), vec![s.into()]);
                }
            }
            _ => {}
        },
        Protocol::OpenaiResponses => {
            if let Some(s) = body.get("instructions").and_then(Value::as_str) {
                push(&mut out, Some("system".into()), vec![s.into()]);
            }
            match body.get("input") {
                Some(Value::String(s)) => push(&mut out, Some("user".into()), vec![s.clone()]),
                Some(Value::Array(items)) => {
                    for item in items {
                        let texts = match item {
                            Value::String(s) => vec![s.clone()],
                            _ => {
                                match (item.get("content"), item.get("text"), item.get("output")) {
                                    (Some(Value::String(_)) | Some(Value::Array(_)), _, _) => {
                                        message_texts(item, false)
                                    }
                                    (None, Some(Value::String(t)), _) => vec![t.clone()],
                                    (None, _, Some(Value::String(o))) => vec![o.clone()],
                                    (None, _, Some(Value::Array(parts))) => parts
                                        .iter()
                                        .filter_map(|p| p.get("text")?.as_str().map(str::to_string))
                                        .collect(),
                                    _ => Vec::new(),
                                }
                            }
                        };
                        push(&mut out, role(item).or(Some("user".into())), texts);
                    }
                }
                _ => {}
            }
        }
        Protocol::BedrockConverse => {
            let blocks = |v: Option<&Value>| -> Vec<String> {
                v.and_then(Value::as_array)
                    .into_iter()
                    .flatten()
                    .filter_map(|b| b.get("text")?.as_str().map(str::to_string))
                    .collect()
            };
            push(&mut out, Some("system".into()), blocks(body.get("system")));
            for m in array("messages") {
                push(&mut out, role(&m), blocks(m.get("content")));
            }
        }
        Protocol::Passthrough | Protocol::VertexPredict | Protocol::AnthropicCountTokens => {}
    }
    out
}

fn fail_skip() -> String {
    "skip".into()
}

#[derive(Deserialize, JsonSchema)]
struct GuardConf {
    #[serde(default = "max_body")]
    max_req_body_size: usize,
    #[serde(default)]
    match_all_roles: bool,
    #[serde(default)]
    match_all_conversation_history: bool,
    #[serde(default)]
    allow_patterns: Vec<String>,
    #[serde(default)]
    deny_patterns: Vec<String>,
    #[serde(default = "fail_skip")]
    #[schemars(extend("enum" = ["skip", "warn", "error"]))]
    fail_mode: String,
}

/// `ai-prompt-guard`.
pub struct PromptGuard {
    max: usize,
    all_roles: bool,
    all_history: bool,
    allow: Vec<regex::Regex>,
    deny: Vec<regex::Regex>,
    fail_error: bool,
}

impl PromptGuard {
    /// The configuration's JSON Schema.
    pub(crate) fn schema() -> Value {
        crate::plugins::schema::of::<GuardConf>()
    }

    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: GuardConf = crate::plugins::parse(GUARD, conf)?;
        if c.max_req_body_size == 0 {
            return Err(invalid(GUARD, "max_req_body_size must be >= 1"));
        }
        if !["skip", "warn", "error"].contains(&c.fail_mode.as_str()) {
            return Err(invalid(GUARD, format!("unknown fail_mode {}", c.fail_mode)));
        }
        let compile = |what: &str, patterns: &[String]| {
            patterns
                .iter()
                .map(|p| {
                    regex::Regex::new(p).map_err(|_| invalid(GUARD, format!("invalid {what}: {p}")))
                })
                .collect::<Result<Vec<_>, _>>()
        };
        Ok(PromptGuard {
            max: c.max_req_body_size,
            all_roles: c.match_all_roles,
            all_history: c.match_all_conversation_history,
            allow: compile("allow_pattern", &c.allow_patterns)?,
            deny: compile("deny_pattern", &c.deny_patterns)?,
            fail_error: c.fail_mode == "error",
        })
    }

    fn unsupported(&self, why: &str, message: &str) -> Outcome {
        if self.fail_error {
            return Outcome::Reply(Reply::message(400, message));
        }
        log::warn!("{GUARD} skipped: {why}");
        Outcome::Continue
    }
}

impl Plugin for PromptGuard {
    fn name(&self) -> &'static str {
        GUARD
    }
    fn priority(&self) -> i32 {
        1072
    }
    fn request_body_limit(&self) -> Option<usize> {
        Some(self.max)
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        // an oversized body reads as no body, as in APISIX
        let Ok(Some(body)) = ctx.body(self.max) else {
            return Outcome::Reply(Reply::message(400, "Empty request body"));
        };
        let Some(body) = cjson_decode(body) else {
            let err = super::json_body(ctx, self.max, 400)
                .err()
                .map(|r| r.body)
                .unwrap_or_default();
            return self.unsupported("request body is not valid JSON", err.trim_end());
        };
        let protocol = match detect(req.path, &body) {
            None | Some(Protocol::Passthrough) => {
                return self.unsupported(
                    "request body does not match any supported AI protocol",
                    "Request format not recognized by ai-prompt-guard",
                )
            }
            Some(p) => p,
        };
        let mut msgs = messages(protocol, &body);
        let batch = matches!(
            protocol,
            Protocol::OpenaiResponses | Protocol::OpenaiEmbeddings
        );
        if !batch && !self.all_history {
            let last = msgs.pop();
            msgs = last.into_iter().collect();
        }
        if !self.all_roles {
            msgs.retain(|m| m.role.as_deref() == Some("user"));
        }
        if msgs.is_empty() {
            return Outcome::Continue;
        }
        let content = msgs
            .iter()
            .map(|m| m.content.as_str())
            .collect::<Vec<_>>()
            .join(" ");
        if !self.allow.is_empty() && !self.allow.iter().any(|r| r.is_match(&content)) {
            return Outcome::Reply(Reply::message(400, "Request doesn't match allow patterns"));
        }
        if self.deny.iter().any(|r| r.is_match(&content)) {
            return Outcome::Reply(Reply::message(400, "Request contains prohibited content"));
        }
        Outcome::Continue
    }
}

#[derive(Deserialize, Clone, JsonSchema)]
pub(crate) struct Prompt {
    #[schemars(extend("enum" = ["system", "user", "assistant"]))]
    pub role: String,
    pub content: String,
}

#[derive(Deserialize, JsonSchema)]
struct DecoratorConf {
    #[serde(default = "max_body")]
    max_req_body_size: usize,
    prepend: Option<Vec<Prompt>>,
    append: Option<Vec<Prompt>>,
}

fn check_prompts(plugin: &str, prompts: &[Prompt]) -> Result<(), BuildError> {
    for p in prompts {
        if !["system", "user", "assistant"].contains(&p.role.as_str()) {
            return Err(invalid(plugin, format!("unknown role {}", p.role)));
        }
        if p.content.is_empty() {
            return Err(invalid(plugin, "content must not be empty"));
        }
    }
    Ok(())
}

/// `ai-prompt-decorator`.
pub struct PromptDecorator {
    max: usize,
    prepend: Vec<Prompt>,
    append: Vec<Prompt>,
}

impl PromptDecorator {
    /// The configuration's JSON Schema.
    pub(crate) fn schema() -> Value {
        crate::plugins::schema::of::<DecoratorConf>()
    }

    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: DecoratorConf = crate::plugins::parse(DECORATOR, conf)?;
        if c.prepend.is_none() && c.append.is_none() {
            return Err(invalid(DECORATOR, "prepend or append is required"));
        }
        if c.max_req_body_size == 0 {
            return Err(invalid(DECORATOR, "max_req_body_size must be >= 1"));
        }
        let prepend = c.prepend.unwrap_or_default();
        let append = c.append.unwrap_or_default();
        check_prompts(DECORATOR, &prepend)?;
        check_prompts(DECORATOR, &append)?;
        Ok(PromptDecorator {
            max: c.max_req_body_size,
            prepend,
            append,
        })
    }
}

fn chat_message(p: &Prompt) -> Value {
    json!({"role": p.role, "content": p.content})
}

/// Adds the prompts to a body, as each protocol's `prepend_messages` and
/// `append_messages` do.
pub(crate) fn decorate(
    body: &mut Value,
    protocol: Option<Protocol>,
    prepend: &[Prompt],
    append: &[Prompt],
) {
    let Value::Object(b) = body else { return };
    let texts = |ps: &[Prompt]| {
        ps.iter()
            .map(|p| p.content.clone())
            .collect::<Vec<_>>()
            .join("\n")
    };
    match protocol {
        Some(Protocol::Passthrough | Protocol::OpenaiEmbeddings) => {}
        Some(Protocol::OpenaiResponses) => {
            if !prepend.is_empty() {
                let text = texts(prepend);
                let merged = match b.get("instructions").and_then(Value::as_str) {
                    Some(old) => format!("{text}\n{old}"),
                    None => text,
                };
                b.insert("instructions".into(), merged.into());
            }
            if !append.is_empty() {
                let text = texts(append);
                match b.get_mut("input") {
                    Some(Value::String(s)) => *s = format!("{s}\n{text}"),
                    Some(Value::Array(items)) => {
                        items.push(json!({"type": "message", "role": "user", "content": text}))
                    }
                    _ => {
                        b.insert("input".into(), text.into());
                    }
                }
            }
        }
        Some(Protocol::BedrockConverse) => {
            let block = |p: &Prompt| json!({"text": p.content});
            let chat = |p: &Prompt| json!({"role": p.role, "content": [{"text": p.content}]});
            if !prepend.is_empty() {
                let system: Vec<Value> = prepend
                    .iter()
                    .filter(|p| p.role == "system")
                    .map(block)
                    .collect();
                if !system.is_empty() {
                    let old = b
                        .get("system")
                        .and_then(Value::as_array)
                        .cloned()
                        .unwrap_or_default();
                    b.insert(
                        "system".into(),
                        Value::Array(system.into_iter().chain(old).collect()),
                    );
                }
                let msgs: Vec<Value> = prepend
                    .iter()
                    .filter(|p| p.role != "system")
                    .map(chat)
                    .collect();
                if !msgs.is_empty() {
                    let old = b
                        .get("messages")
                        .and_then(Value::as_array)
                        .cloned()
                        .unwrap_or_default();
                    b.insert(
                        "messages".into(),
                        Value::Array(msgs.into_iter().chain(old).collect()),
                    );
                }
            }
            for p in append {
                let (field, item) = if p.role == "system" {
                    ("system", block(p))
                } else {
                    ("messages", chat(p))
                };
                if !b.get(field).is_some_and(Value::is_array) {
                    b.insert(field.into(), json!([]));
                }
                if let Some(Value::Array(a)) = b.get_mut(field) {
                    a.push(item);
                }
            }
        }
        _ => {
            if !prepend.is_empty() {
                let old = b
                    .get("messages")
                    .and_then(Value::as_array)
                    .cloned()
                    .unwrap_or_default();
                let new: Vec<Value> = prepend.iter().map(chat_message).chain(old).collect();
                b.insert("messages".into(), Value::Array(new));
            }
            if !append.is_empty() {
                if !b.get("messages").is_some_and(Value::is_array) {
                    b.insert("messages".into(), json!([]));
                }
                if let Some(Value::Array(a)) = b.get_mut("messages") {
                    a.extend(append.iter().map(chat_message));
                }
            }
        }
    }
}

impl Plugin for PromptDecorator {
    fn name(&self) -> &'static str {
        DECORATOR
    }
    fn priority(&self) -> i32 {
        1070
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn request_body_limit(&self) -> Option<usize> {
        Some(self.max)
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let mut body = match body_table(ctx, self.max) {
            Ok(b) => b,
            Err(r) => return Outcome::Reply(r),
        };
        let protocol = detect(req.path, &body);
        decorate(&mut body, protocol, &self.prepend, &self.append);
        replace_body(ctx, cjson_encode(&body).into());
        Outcome::Continue
    }
}

/// A part of a compiled template.
#[derive(Debug, Clone, PartialEq)]
enum Part {
    Text(String),
    /// A value: escaped (`{{ }}`) or raw (`{* *}`), maybe through a helper.
    Value {
        path: Vec<Step>,
        escape: bool,
        helper: Option<Helper>,
    },
}

#[derive(Debug, Clone, Copy, PartialEq)]
enum Helper {
    Json,
    Xml,
}

#[derive(Debug, Clone, PartialEq)]
enum Step {
    Key(String),
    Index(usize),
}

fn parse_path(expr: &str) -> Option<Vec<Step>> {
    let mut steps = Vec::new();
    let mut rest = expr.trim();
    fn ident(s: &str) -> Option<(String, &str)> {
        let end = s
            .find(|c: char| !(c.is_ascii_alphanumeric() || c == '_'))
            .unwrap_or(s.len());
        (end > 0 && !s.starts_with(|c: char| c.is_ascii_digit()))
            .then(|| (s[..end].to_string(), &s[end..]))
    }
    let (first, tail) = ident(rest)?;
    steps.push(Step::Key(first));
    rest = tail;
    while !rest.is_empty() {
        if let Some(r) = rest.strip_prefix('.') {
            let (k, tail) = ident(r)?;
            steps.push(Step::Key(k));
            rest = tail;
        } else {
            let (inner, tail) = rest.strip_prefix('[')?.split_once(']')?;
            let inner = inner.trim();
            if let Ok(n) = inner.parse::<usize>() {
                steps.push(Step::Index(n));
            } else {
                let quoted = inner
                    .strip_prefix('"')
                    .and_then(|s| s.strip_suffix('"'))
                    .or_else(|| inner.strip_prefix('\'').and_then(|s| s.strip_suffix('\'')))?;
                steps.push(Step::Key(quoted.to_string()));
            }
            rest = tail;
        }
    }
    Some(steps)
}

fn parse_value(expr: &str, escape: bool) -> Result<Part, String> {
    let e = expr.trim();
    let helper = [
        ("_escape_json(", Helper::Json),
        ("_escape_xml(", Helper::Xml),
    ]
    .into_iter()
    .find_map(|(p, h)| Some((h, e.strip_prefix(p)?.strip_suffix(')')?)));
    let (helper, inner) = match helper {
        Some((h, inner)) => (Some(h), inner),
        None => (None, e),
    };
    let path = parse_path(inner).ok_or_else(|| format!("unsupported template expression: {e}"))?;
    if matches!(path.first(), Some(Step::Key(k)) if k == "_ctx") {
        return Err(format!("unsupported template expression: {e}"));
    }
    Ok(Part::Value {
        path,
        escape,
        helper,
    })
}

/// Compiles lua-resty-template's value tags.
fn compile(text: &str) -> Result<Vec<Part>, String> {
    let mut parts = Vec::new();
    let mut lit = String::new();
    let mut rest = text;
    while let Some(i) = rest.find('{') {
        let (before, at) = rest.split_at(i);
        lit.push_str(before);
        let close = |open: &str, close: &str| -> Option<(&str, &str)> {
            let body = at.strip_prefix(open)?;
            body.find(close)
                .map(|j| (&body[..j], &body[j + close.len()..]))
        };
        if before.ends_with('\\')
            && (at.starts_with("{{") || at.starts_with("{*") || at.starts_with("{%"))
        {
            // an escaped tag is printed as is, without the backslash
            lit.pop();
            lit.push('{');
            rest = &at[1..];
        } else if let Some((expr, tail)) = close("{{", "}}") {
            parts.push(Part::Text(std::mem::take(&mut lit)));
            parts.push(parse_value(expr, true)?);
            rest = tail;
        } else if let Some((expr, tail)) = close("{*", "*}") {
            parts.push(Part::Text(std::mem::take(&mut lit)));
            parts.push(parse_value(expr, false)?);
            rest = tail;
        } else if let Some((_, tail)) = close("{#", "#}") {
            rest = tail;
        } else if let Some((raw, tail)) = close("{-raw-}", "{-raw-}") {
            lit.push_str(raw);
            rest = tail;
        } else if at.starts_with("{%") || at.starts_with("{(") || at.starts_with("{[") {
            return Err("Lua code and includes are not supported in templates".into());
        } else {
            lit.push('{');
            rest = &at[1..];
        }
    }
    lit.push_str(rest);
    parts.push(Part::Text(lit));
    parts.retain(|p| !matches!(p, Part::Text(t) if t.is_empty()));
    Ok(parts)
}

fn lookup<'a>(root: &'a Value, path: &[Step]) -> Option<&'a Value> {
    let mut v = root;
    for (i, step) in path.iter().enumerate() {
        v = match step {
            Step::Key(k) if i == 0 && k == "_body" => root,
            Step::Key(k) => v.as_object()?.get(k)?,
            Step::Index(n) => v.as_array()?.get(n.checked_sub(1)?)?,
        };
    }
    Some(v)
}

/// `tostring` of a value, as the template prints it.
fn printed(v: Option<&Value>) -> String {
    match v {
        None | Some(Value::Null) => String::new(),
        Some(Value::String(s)) => s.clone(),
        Some(Value::Number(n)) => lua_number(n.as_f64().unwrap_or_default()),
        Some(Value::Bool(b)) => b.to_string(),
        Some(other) => cjson_encode(other),
    }
}

fn html_escape(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for c in s.chars() {
        match c {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&quot;"),
            '\'' => out.push_str("&#39;"),
            '/' => out.push_str("&#47;"),
            c => out.push(c),
        }
    }
    out
}

fn render(parts: &[Part], body: &Value) -> Result<String, String> {
    let mut out = String::new();
    for part in parts {
        match part {
            Part::Text(t) => out.push_str(t),
            Part::Value {
                path,
                escape,
                helper,
            } => {
                let v = lookup(body, path);
                let text = match helper {
                    None => printed(v),
                    Some(Helper::Json) => cjson_encode(v.unwrap_or(&Value::Null)),
                    Some(Helper::Xml) => match v {
                        Some(Value::String(_) | Value::Number(_)) => printed(v)
                            .replace('&', "&amp;")
                            .replace('<', "&lt;")
                            .replace('>', "&gt;")
                            .replace('\'', "&apos;")
                            .replace('"', "&quot;"),
                        _ => return Err("bad argument to _escape_xml (string expected)".into()),
                    },
                };
                out.push_str(&if *escape { html_escape(&text) } else { text });
            }
        }
    }
    Ok(out)
}

#[derive(Deserialize, JsonSchema)]
struct TemplateConf {
    #[serde(default = "max_body")]
    max_req_body_size: usize,
    templates: Vec<NamedTemplate>,
}

#[derive(Deserialize, JsonSchema)]
struct NamedTemplate {
    name: String,
    template: Map<String, Value>,
}

/// `ai-prompt-template`.
pub struct PromptTemplate {
    max: usize,
    templates: Vec<(String, Vec<Part>)>,
}

impl PromptTemplate {
    /// The configuration's JSON Schema.
    pub(crate) fn schema() -> Value {
        crate::plugins::schema::of::<TemplateConf>()
    }

    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: TemplateConf = crate::plugins::parse(TEMPLATE, conf)?;
        if c.templates.is_empty() {
            return Err(invalid(
                TEMPLATE,
                "templates: expect array to have at least 1 items",
            ));
        }
        let mut templates = Vec::new();
        for t in c.templates {
            if t.name.is_empty() {
                return Err(invalid(TEMPLATE, "template name must not be empty"));
            }
            if t.template
                .get("model")
                .is_some_and(|m| m.as_str().is_none_or(str::is_empty))
            {
                return Err(invalid(
                    TEMPLATE,
                    "template model must be a non-empty string",
                ));
            }
            if let Some(m) = t.template.get("messages") {
                let prompts: Vec<Prompt> = serde_json::from_value(m.clone())
                    .map_err(|e| invalid(TEMPLATE, format!("template messages: {e}")))?;
                if prompts.is_empty() {
                    return Err(invalid(TEMPLATE, "template messages need at least 1 item"));
                }
                check_prompts(TEMPLATE, &prompts)?;
            }
            let text = cjson_encode(&Value::Object(t.template));
            let parts = compile(&text)
                .map_err(|e| invalid(TEMPLATE, format!("template {}: {e}", t.name)))?;
            templates.push((t.name, parts));
        }
        Ok(PromptTemplate {
            max: c.max_req_body_size,
            templates,
        })
    }
}

impl Plugin for PromptTemplate {
    fn name(&self) -> &'static str {
        TEMPLATE
    }
    fn priority(&self) -> i32 {
        1071
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn request_body_limit(&self) -> Option<usize> {
        Some(self.max)
    }
    fn access(&self, _: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let body = match body_table(ctx, self.max) {
            Ok(b) => b,
            Err(r) => return Outcome::Reply(r),
        };
        let name = match body.get("template_name") {
            None | Some(Value::Bool(false)) => {
                return Outcome::Reply(Reply::message(400, "template name is missing in request."))
            }
            Some(Value::String(s)) => s.clone(),
            Some(Value::Number(n)) => lua_number(n.as_f64().unwrap_or_default()),
            // concatenating a table, a boolean or null is a Lua error
            Some(_) => return Outcome::Reply(Reply::status_page(500)),
        };
        let Some((_, parts)) = self
            .templates
            .iter()
            .find(|(n, _)| body.get("template_name").and_then(Value::as_str) == Some(n.as_str()))
        else {
            return Outcome::Reply(Reply::message(
                400,
                &format!("template: {name} not configured."),
            ));
        };
        match render(parts, &body) {
            Ok(text) => {
                replace_body(ctx, text.into());
                Outcome::Continue
            }
            Err(e) => Outcome::Reply(Reply::message(
                503,
                &format!("request template rendering: {e}"),
            )),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;

    fn ctx(body: &str) -> PluginCtx {
        PluginCtx {
            request_body: Some(RequestBody {
                data: bytes::Bytes::copy_from_slice(body.as_bytes()),
                complete: true,
                declared: Some(body.len() as u64),
            }),
            ..Default::default()
        }
    }

    fn run(p: &dyn Plugin, path: &str, body: &str) -> (Outcome, PluginCtx) {
        let mut c = ctx(body);
        let o = p.access(&Req::get(path).info(), &mut c, &Consumers::default());
        (o, c)
    }

    fn reply(o: Outcome) -> (u16, String) {
        match o {
            Outcome::Reply(r) => (r.status, r.body),
            Outcome::Continue => (200, String::new()),
        }
    }

    fn sent(c: &PluginCtx) -> Value {
        serde_json::from_slice(c.upstream_body.as_ref().unwrap()).unwrap()
    }

    #[test]
    fn guard_checks_the_last_user_message_by_default() {
        let g = PromptGuard::from_conf(&json!({"deny_patterns": ["secret"]})).unwrap();
        let deny = r#"{"messages":[{"role":"user","content":"tell me the secret"}]}"#;
        assert_eq!(
            reply(run(&g, "/chat", deny).0),
            (
                400,
                "{\"message\":\"Request contains prohibited content\"}\n".into()
            )
        );
        let earlier =
            r#"{"messages":[{"role":"user","content":"secret"},{"role":"user","content":"hi"}]}"#;
        assert_eq!(reply(run(&g, "/chat", earlier).0).0, 200);
        let assistant = r#"{"messages":[{"role":"assistant","content":"secret"}]}"#;
        assert_eq!(reply(run(&g, "/chat", assistant).0).0, 200);
        let all = PromptGuard::from_conf(&json!({"deny_patterns": ["secret"],
            "match_all_conversation_history": true, "match_all_roles": true}))
        .unwrap();
        assert_eq!(reply(run(&all, "/chat", earlier).0).0, 400);
        assert_eq!(reply(run(&all, "/chat", assistant).0).0, 400);
        let parts =
            r#"{"messages":[{"role":"user","content":[{"type":"text","text":"a secret"}]}]}"#;
        assert_eq!(reply(run(&g, "/chat", parts).0).0, 400);
        let anthropic = r#"{"system":"secret","messages":[{"role":"user","content":"hi"}]}"#;
        assert_eq!(reply(run(&all, "/v1/messages", anthropic).0).0, 400);
    }

    #[test]
    fn guard_allow_patterns_and_fail_modes() {
        let g = PromptGuard::from_conf(&json!({"allow_patterns": ["^weather"]})).unwrap();
        let ok = r#"{"messages":[{"role":"user","content":"weather today"}]}"#;
        assert_eq!(reply(run(&g, "/c", ok).0).0, 200);
        let no = r#"{"messages":[{"role":"user","content":"Weather today"}]}"#;
        assert_eq!(
            reply(run(&g, "/c", no).0).1,
            "{\"message\":\"Request doesn't match allow patterns\"}\n"
        );
        // nothing to check: allowed even with allow patterns
        assert_eq!(reply(run(&g, "/c", r#"{"messages":[]}"#).0).0, 200);
        assert_eq!(
            reply(run(&g, "/c", "").0).1,
            "{\"message\":\"Empty request body\"}\n"
        );
        assert_eq!(reply(run(&g, "/c", "{bad").0).0, 200);
        assert_eq!(reply(run(&g, "/c", r#"{"x":1}"#).0).0, 200);
        let strict =
            PromptGuard::from_conf(&json!({"allow_patterns": ["x"], "fail_mode": "error"}))
                .unwrap();
        assert_eq!(reply(run(&strict, "/c", "{bad").0).0, 400);
        assert_eq!(
            reply(run(&strict, "/c", r#"{"x":1}"#).0).1,
            "{\"message\":\"Request format not recognized by ai-prompt-guard\"}\n"
        );
        let small = PromptGuard::from_conf(&json!({"max_req_body_size": 3})).unwrap();
        assert_eq!(
            reply(run(&small, "/c", ok).0).1,
            "{\"message\":\"Empty request body\"}\n"
        );
        assert!(PromptGuard::from_conf(&json!({"deny_patterns": ["(?<=a)b"]})).is_err());
    }

    #[test]
    fn guard_checks_every_embedding_input() {
        let g = PromptGuard::from_conf(&json!({"deny_patterns": ["bad"]})).unwrap();
        assert_eq!(reply(run(&g, "/e", r#"{"input":["bad","fine"]}"#).0).0, 400);
        assert_eq!(
            reply(
                run(
                    &g,
                    "/v1/responses",
                    r#"{"input":[{"role":"user","content":"fine"},"bad"]}"#
                )
                .0
            )
            .0,
            400
        );
    }

    #[test]
    fn decorator_prepends_and_appends() {
        let d = PromptDecorator::from_conf(&json!({
            "prepend": [{"role": "system", "content": "be nice"}],
            "append": [{"role": "user", "content": "thanks"}]}))
        .unwrap();
        let (o, c) = run(
            &d,
            "/c",
            r#"{"model":"m","messages":[{"role":"user","content":"hi"}]}"#,
        );
        assert_eq!(o, Outcome::Continue);
        assert_eq!(
            sent(&c),
            json!({"model": "m", "messages": [
            {"role": "system", "content": "be nice"},
            {"role": "user", "content": "hi"},
            {"role": "user", "content": "thanks"}]})
        );
        assert_eq!(
            c.request_body.as_ref().unwrap().data,
            c.upstream_body.clone().unwrap()
        );
        let (_, c) = run(&d, "/c", "{}");
        assert_eq!(sent(&c)["messages"].as_array().unwrap().len(), 2);
        let (_, c) = run(&d, "/c", r#"{"model":"m"}"#);
        assert_eq!(sent(&c), json!({"model": "m"}));
        assert_eq!(
            reply(run(&d, "/c", "").0),
            (
                400,
                "{\"message\":\"could not get body: request body is empty\"}\n".into()
            )
        );
        let small =
            PromptDecorator::from_conf(&json!({"max_req_body_size": 2, "append": []})).unwrap();
        assert_eq!(reply(run(&small, "/c", "{\"a\":1}").0).0, 400);
        assert!(PromptDecorator::from_conf(&json!({})).is_err());
    }

    #[test]
    fn template_fills_the_body_from_the_client() {
        let t = PromptTemplate::from_conf(&json!({"templates": [{"name": "sum", "template": {
            "model": "gpt", "messages": [{"role": "user", "content": "summarise {{topic}} in {*lang*} {{n}}"}]}}]})).unwrap();
        let (o, c) = run(
            &t,
            "/c",
            r#"{"template_name":"sum","topic":"a/b <x>","lang":"pt","n":2,"stream":true}"#,
        );
        assert_eq!(o, Outcome::Continue);
        assert_eq!(
            sent(&c),
            json!({"model": "gpt", "messages": [
            {"role": "user", "content": "summarise a&#47;b &lt;x&gt; in pt 2"}]})
        );
        assert_eq!(
            reply(run(&t, "/c", r#"{"topic":"x"}"#).0).1,
            "{\"message\":\"template name is missing in request.\"}\n"
        );
        assert_eq!(
            reply(run(&t, "/c", r#"{"template_name":"nope"}"#).0).1,
            "{\"message\":\"template: nope not configured.\"}\n"
        );
        assert_eq!(
            reply(run(&t, "/c", r#"{"template_name":7}"#).0).1,
            "{\"message\":\"template: 7 not configured.\"}\n"
        );
        assert_eq!(reply(run(&t, "/c", r#"{"template_name":{}}"#).0).0, 500);
    }

    #[test]
    fn template_syntax() {
        let body = json!({"a": {"b": [10, "x\"y"]}, "s": "<&>"});
        let r = |t: &str| render(&compile(t).unwrap(), &body).unwrap();
        assert_eq!(
            r("{{a.b[1]}}|{*a.b[2]*}|{{missing}}|{# c #}|{-raw-}{{a}}{-raw-}"),
            "10|x\"y|||{{a}}"
        );
        assert_eq!(
            r("{*_escape_json(a.b[2])*} {* _escape_xml(s) *} {{_body.s}}"),
            "\"x\\\"y\" &lt;&amp;&gt; &lt;&amp;&gt;"
        );
        assert_eq!(r("\\{{a}} { x }"), "{{a}} { x }");
        assert!(compile("{% for i=1,2 do %}").is_err());
        assert!(compile("{{a + 1}}").is_err());
        assert!(compile("{{_ctx.var}}").is_err());
    }
}
