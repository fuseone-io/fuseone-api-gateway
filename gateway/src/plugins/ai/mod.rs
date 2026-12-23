// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The AI gateway: plugins that put LLM providers behind a route, as
//! APISIX 3.21's ai-proxy, ai-proxy-multi, ai-rate-limiting and the prompt
//! plugins (guard, decorator, template).
//!
//! ai-proxy and ai-proxy-multi read the request in their access phase and
//! set an [`Origin`](crate::plugins::Origin): once every plugin has run, the
//! gateway calls the provider itself, as APISIX's `before_proxy` does, and
//! streams its answer back. What they learn on the way (the instance
//! picked, token usage) is kept in [`AiCtx`] for ai-rate-limiting, the
//! `llm_*` variables and the metrics.

pub mod cache;
pub mod convert;
pub mod cost_expr;
pub mod eventstream;
pub mod guard;
pub mod lakera;
pub mod moderation;
pub mod prompt;
pub mod provider;
pub mod proxy;
pub mod rag;
pub mod rate_limiting;
pub mod rewrite;
pub mod semantic;
pub mod sse;

use crate::lua::{cjson_decode, lua_number};
use crate::plugins::{PluginCtx, Reply, RequestInfo};
use serde_json::Value;

/// The body bytes APISIX reads at most by default (64 MiB).
pub const DEFAULT_MAX_BODY: usize = 67_108_864;

/// What a client speaks, as APISIX's ai-protocols detect it.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Protocol {
    OpenaiChat,
    OpenaiEmbeddings,
    OpenaiResponses,
    AnthropicMessages,
    BedrockConverse,
    Passthrough,
    /// Vertex AI's predict API: only a converter's target, never a client's.
    VertexPredict,
    /// Anthropic's `/v1/messages/count_tokens` (fuseone-gw only: APISIX
    /// reads it as OpenAI chat).
    AnthropicCountTokens,
}

impl Protocol {
    pub fn name(self) -> &'static str {
        match self {
            Protocol::OpenaiChat => "openai-chat",
            Protocol::OpenaiEmbeddings => "openai-embeddings",
            Protocol::OpenaiResponses => "openai-responses",
            Protocol::AnthropicMessages => "anthropic-messages",
            Protocol::BedrockConverse => "bedrock-converse",
            Protocol::Passthrough => "passthrough",
            Protocol::VertexPredict => "vertex-predict",
            Protocol::AnthropicCountTokens => "anthropic-count-tokens",
        }
    }

    pub fn from_name(name: &str) -> Option<Protocol> {
        [
            Protocol::OpenaiChat,
            Protocol::OpenaiEmbeddings,
            Protocol::OpenaiResponses,
            Protocol::AnthropicMessages,
            Protocol::BedrockConverse,
            Protocol::Passthrough,
        ]
        .into_iter()
        .find(|p| p.name() == name)
    }

    /// Whether a request of this protocol asks for a stream (`stream:
    /// true`, the boolean only). Embeddings never stream.
    pub fn streams(self, body: &Value) -> bool {
        !matches!(
            self,
            Protocol::OpenaiEmbeddings | Protocol::AnthropicCountTokens
        ) && body.get("stream") == Some(&Value::Bool(true))
    }
}

/// Whether a JSON value is a Lua table once decoded (an object or array).
fn is_table(v: &Value) -> bool {
    v.is_object() || v.is_array()
}

/// The client protocol of a request (first match wins), or `None`.
pub fn detect(uri: &str, body: &Value) -> Option<Protocol> {
    let field = |k: &str| body.as_object().and_then(|o| o.get(k));
    if uri.ends_with("/converse") && is_table(body) && field("messages").is_some_and(is_table) {
        return Some(Protocol::BedrockConverse);
    }
    if uri.ends_with("/v1/messages/count_tokens") && is_table(body) {
        return Some(Protocol::AnthropicCountTokens);
    }
    if uri.ends_with("/v1/messages") && is_table(body) {
        return Some(Protocol::AnthropicMessages);
    }
    // cjson's null is a value: `"input": null` counts as present
    if uri.ends_with("/v1/responses") && field("input").is_some() {
        return Some(Protocol::OpenaiResponses);
    }
    if field("messages").is_some_and(is_table) {
        return Some(Protocol::OpenaiChat);
    }
    if field("input").is_some() {
        return Some(Protocol::OpenaiEmbeddings);
    }
    let non_empty = match body {
        Value::Object(o) => !o.is_empty(),
        Value::Array(a) => !a.is_empty(),
        _ => false,
    };
    non_empty.then_some(Protocol::Passthrough)
}

/// A string answered as APISIX's `core.response.exit(code, "text")` does.
pub fn text_reply(status: u16, text: &str) -> Reply {
    Reply {
        status,
        headers: vec![("content-type".into(), "text/plain; charset=utf-8".into())],
        body: text.to_string(),
    }
}

/// The request body as a JSON value, as `get_json_request_body_table(max)`
/// reads it, with APISIX's answers when it cannot.
pub fn json_body(ctx: &PluginCtx, max: usize, too_large: u16) -> Result<(Value, Vec<u8>), Reply> {
    let body = match ctx.body(max) {
        Err(e) => {
            return Err(Reply::message(
                too_large,
                &format!("could not get body: {e}"),
            ))
        }
        Ok(None) => {
            return Err(Reply::message(
                400,
                "could not get body: request body is empty",
            ))
        }
        Ok(Some(b)) => b,
    };
    match cjson_decode(body) {
        Some(v) => Ok((v, body.to_vec())),
        None => Err(Reply::message(
            400,
            &format!("could not parse JSON request body: {}", json_error(body)),
        )),
    }
}

/// Why a body is not JSON, in cjson's words where they can be told.
pub(crate) fn json_error(body: &[u8]) -> String {
    match serde_json::from_slice::<Value>(body) {
        Err(e) if e.is_eof() => "Expected value but found T_END".into(),
        Err(e) => format!("invalid JSON at line {} column {}", e.line(), e.column()),
        Ok(_) => "Found too many nested data structures".into(),
    }
}

/// Encodes a body as APISIX's AI transport does when it changed it
/// (`core.json.canonical_encode`): keys sorted, compact, numbers as
/// rapidjson writes doubles (`1.0` as `1`, `1e300`).
pub fn canonical(v: &Value) -> String {
    let mut out = String::new();
    write_canonical(v, &mut out);
    out
}

fn write_canonical(v: &Value, out: &mut String) {
    match v {
        Value::Number(n) => {
            if let Some(i) = n.as_i64() {
                out.push_str(&i.to_string());
            } else if let Some(u) = n.as_u64() {
                out.push_str(&u.to_string());
            } else {
                let f = n.as_f64().unwrap_or_default();
                if f.fract() == 0.0 && f.abs() < 1e15 {
                    out.push_str(&(f as i64).to_string());
                } else {
                    out.push_str(&format!("{f:?}"));
                }
            }
        }
        Value::Array(a) => {
            out.push('[');
            for (i, item) in a.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                write_canonical(item, out);
            }
            out.push(']');
        }
        Value::Object(m) => {
            // serde_json's map is ordered by key bytes
            out.push('{');
            for (i, (k, item)) in m.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                out.push_str(&crate::lua::cjson_encode(&Value::String(k.clone())));
                out.push(':');
                write_canonical(item, out);
            }
            out.push('}');
        }
        other => out.push_str(&crate::lua::cjson_encode(other)),
    }
}

/// Token counts, normalised across providers (APISIX's `ai_token_usage`).
#[derive(Debug, Clone, Copy, Default, PartialEq)]
pub struct Usage {
    pub prompt: u64,
    pub completion: u64,
    pub total: u64,
    pub cache_read: u64,
    pub cache_creation: u64,
    pub reasoning: u64,
}

fn num(v: Option<&Value>) -> Option<u64> {
    v.and_then(Value::as_f64).map(|f| f.max(0.0) as u64)
}

impl Usage {
    /// OpenAI's `usage` object; `total` defaults to the sum, or to 0 for
    /// stream events (as APISIX's SSE path does).
    pub fn openai(u: &Value, sum_total: bool) -> Usage {
        let prompt = num(u.get("prompt_tokens")).unwrap_or(0);
        let completion = num(u.get("completion_tokens")).unwrap_or(0);
        let details = u.get("prompt_tokens_details");
        let cache_read = num(details.and_then(|d| d.get("cached_tokens")))
            .or_else(|| num(u.get("prompt_cache_hit_tokens")))
            .unwrap_or(0);
        let positive = |v: Option<&Value>| num(v).filter(|n| *n > 0);
        let cache_creation = positive(u.get("cache_creation_input_tokens"))
            .or_else(|| {
                details.and_then(|d| {
                    [
                        "cache_creation_tokens",
                        "cache_write_tokens",
                        "cache_creation_input_tokens",
                    ]
                    .iter()
                    .find_map(|k| positive(d.get(*k)))
                })
            })
            .unwrap_or(0);
        Usage {
            prompt,
            completion,
            total: num(u.get("total_tokens")).unwrap_or(if sum_total {
                prompt + completion
            } else {
                0
            }),
            cache_read,
            cache_creation,
            reasoning: num(u
                .get("completion_tokens_details")
                .and_then(|d| d.get("reasoning_tokens")))
            .unwrap_or(0),
        }
    }

    /// Anthropic's `usage`: the prompt counts the cached tokens too.
    pub fn anthropic(u: &Value) -> Usage {
        let cache_read = num(u.get("cache_read_input_tokens")).unwrap_or(0);
        let cache_creation = num(u.get("cache_creation_input_tokens")).unwrap_or(0);
        let prompt = num(u.get("input_tokens")).unwrap_or(0) + cache_read + cache_creation;
        let completion = num(u.get("output_tokens")).unwrap_or(0);
        Usage {
            prompt,
            completion,
            total: prompt + completion,
            cache_read,
            cache_creation,
            reasoning: 0,
        }
    }

    /// Bedrock's Converse `usage`: the prompt counts the cached tokens.
    pub fn bedrock(u: &Value) -> Usage {
        let cached = |a: &str, b: &str| {
            u.get(a)
                .filter(|v| v.is_number())
                .or_else(|| u.get(b))
                .and_then(|v| num(Some(v)))
                .unwrap_or(0)
        };
        let cache_read = cached("cacheReadInputTokens", "cacheReadInputTokenCount");
        let cache_creation = cached("cacheWriteInputTokens", "cacheWriteInputTokenCount");
        let prompt = num(u.get("inputTokens")).unwrap_or(0) + cache_read + cache_creation;
        let completion = num(u.get("outputTokens")).unwrap_or(0);
        Usage {
            prompt,
            completion,
            total: num(u.get("totalTokens")).unwrap_or(prompt + completion),
            cache_read,
            cache_creation,
            reasoning: 0,
        }
    }

    pub fn embeddings(u: &Value) -> Usage {
        Usage {
            prompt: num(u.get("prompt_tokens")).unwrap_or(0),
            total: num(u.get("total_tokens")).unwrap_or(0),
            ..Usage::default()
        }
    }

    /// The usage of `protocol`'s answer, from its `usage` object.
    pub fn of(protocol: Protocol, u: &Value) -> Option<Usage> {
        if !u.is_object() {
            return None;
        }
        match protocol {
            Protocol::OpenaiChat => Some(Usage::openai(u, true)),
            Protocol::AnthropicMessages => Some(Usage::anthropic(u)),
            Protocol::OpenaiEmbeddings => Some(Usage::embeddings(u)),
            Protocol::BedrockConverse => Some(Usage::bedrock(u)),
            _ => None,
        }
    }

    /// Merges a later stream event's usage: only counts above 0 replace,
    /// and the total is at least prompt + completion.
    pub fn merge(&mut self, later: &Usage) {
        let take = |mine: &mut u64, theirs: u64| {
            if theirs > 0 {
                *mine = theirs;
            }
        };
        take(&mut self.prompt, later.prompt);
        take(&mut self.completion, later.completion);
        take(&mut self.total, later.total);
        take(&mut self.cache_read, later.cache_read);
        take(&mut self.cache_creation, later.cache_creation);
        take(&mut self.reasoning, later.reasoning);
        self.total = self.total.max(self.prompt + self.completion);
    }

    /// The count a rate-limiting strategy charges.
    pub fn get(&self, strategy: &str) -> u64 {
        match strategy {
            "prompt_tokens" => self.prompt,
            "completion_tokens" => self.completion,
            _ => self.total,
        }
    }
}

/// What the AI plugins know of a request, for the plugins after them, the
/// `llm_*` variables and the metrics.
#[derive(Debug, Default)]
pub struct AiCtx {
    /// The instance that answers (`ai-proxy-<provider>`, or ai-proxy-multi's
    /// instance name): APISIX's `picked_ai_instance_name`.
    pub instance: String,
    pub client_protocol: Option<Protocol>,
    pub stream: bool,
    /// The model the client asked for, and the one sent upstream.
    pub request_model: String,
    pub model: String,
    pub usage: Option<Usage>,
    /// The provider's own usage object (ai-rate-limiting's `cost_expr`).
    pub raw_usage: Option<Value>,
    /// Milliseconds to the first byte of the answer, and to its end.
    pub ttft_ms: u64,
    pub upstream_ms: u64,
    pub tool_count: usize,
    pub has_tool_calls: bool,
    pub end_user_id: String,
    pub response_text: String,
    /// Refused by ai-rate-limiting: nothing to charge.
    pub rate_limited: bool,
    /// The guards' response filters.
    pub guards: guard::Guards,
    /// The answer is complete (`llm_request_done`).
    pub done: bool,
    /// `response_text` is set (`llm_response_text` is not nil): for a stream,
    /// once its usage or its last event came.
    pub text_ready: bool,
    /// Counts the reads of a stream, and the texts of the last one
    /// (`llm_response_chunk_seq`, `llm_response_contents_in_chunk`).
    pub chunk_seq: u64,
    pub chunk_texts: Vec<String>,
    /// The stream reported its usage, or an error.
    pub stream_usage: bool,
    pub stream_failed: bool,
    /// The stream was cut short (a limit, a broken connection).
    pub aborted: bool,
    /// `llm_content_risk_level`, set by the moderation plugins.
    pub risk_level: Option<String>,
    /// The instance picked, and switched to on a fallback
    /// (`picked_ai_instance`).
    pub picked: Option<std::sync::Arc<provider::Instance>>,
    /// What ai-cache did with the request.
    pub cache: Option<Box<cache::State>>,
}

/// The `llm_*` (and `request_type`, `request_llm_model`) variables.
pub fn var(name: &str, ctx: &PluginCtx) -> Option<String> {
    let ai = ctx.ai.as_deref();
    let usage = ai.and_then(|a| a.usage).unwrap_or_default();
    let n = |v: u64| Some(v.to_string());
    match name {
        "request_type" => Some(match ai.and_then(|a| a.client_protocol) {
            None => "traditional_http".into(),
            Some(_) if ai.is_some_and(|a| a.stream) => "ai_stream".into(),
            Some(_) => "ai_chat".into(),
        }),
        "request_llm_model" => Some(ai.map(|a| a.request_model.clone()).unwrap_or_default()),
        "llm_model" => Some(ai.map(|a| a.model.clone()).unwrap_or_default()),
        "llm_time_to_first_token" => n(ai.map_or(0, |a| a.ttft_ms)),
        "llm_prompt_tokens" => n(usage.prompt),
        "llm_completion_tokens" => n(usage.completion),
        "llm_total_tokens" => n(usage.total),
        "llm_cache_read_input_tokens" => n(usage.cache_read),
        "llm_cache_creation_input_tokens" => n(usage.cache_creation),
        "llm_reasoning_tokens" => n(usage.reasoning),
        "llm_stream" => Some(ai.is_some_and(|a| a.stream).to_string()),
        "llm_tool_count" => n(ai.map_or(0, |a| a.tool_count as u64)),
        "llm_has_tool_calls" => Some(ai.is_some_and(|a| a.has_tool_calls).to_string()),
        "llm_end_user_id" => Some(ai.map(|a| a.end_user_id.clone()).unwrap_or_default()),
        "llm_content_risk_level" => Some(ai.and_then(|a| a.risk_level.clone()).unwrap_or_default()),
        _ => None,
    }
}

/// Reads and detects an AI request as APISIX's `detect_request_type` does
/// (ai-proxy and ai-proxy-multi's access phase).
pub fn read_request(req: &RequestInfo, ctx: &mut PluginCtx, max: usize) -> Result<Request, Reply> {
    let ct = req.header("content-type").unwrap_or("application/json");
    if !ct.starts_with("application/json") {
        return Err(text_reply(
            400,
            &format!("unsupported content-type: {ct}, only application/json is supported"),
        ));
    }
    let (body, raw) = json_body(ctx, max, 413)?;
    if matches!(body, Value::Number(_) | Value::Bool(_) | Value::Null) {
        // `body.model` on a scalar is a Lua error
        return Err(Reply::status_page(500));
    }
    let protocol = detect(req.path, &body)
        .ok_or_else(|| text_reply(400, "no matching AI protocol for the request"))?;
    let ai = ctx.ai.get_or_insert_with(Default::default);
    if let Some(model) = body
        .get("model")
        .filter(|m| !matches!(m, Value::Null | Value::Bool(false)))
    {
        ai.request_model = match model {
            Value::String(s) => s.clone(),
            Value::Number(n) => lua_number(n.as_f64().unwrap_or_default()),
            other => other.to_string(),
        };
    }
    ai.client_protocol = Some(protocol);
    ai.stream = protocol.streams(&body);
    Ok(Request {
        protocol,
        body,
        raw: raw.into(),
    })
}

/// An AI request as read in the access phase.
#[derive(Debug, Clone)]
pub struct Request {
    pub protocol: Protocol,
    pub body: Value,
    /// The bytes as received (sent as they are when nothing changes them).
    pub raw: bytes::Bytes,
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn detects_protocols_in_apisix_order() {
        let chat = json!({"messages": [{"role": "user", "content": "hi"}]});
        assert_eq!(detect("/chat", &chat), Some(Protocol::OpenaiChat));
        assert_eq!(
            detect("/x/v1/messages", &chat),
            Some(Protocol::AnthropicMessages)
        );
        assert_eq!(
            detect("/v1/messages", &json!({})),
            Some(Protocol::AnthropicMessages)
        );
        assert_eq!(
            detect("/a/converse", &chat),
            Some(Protocol::BedrockConverse)
        );
        assert_eq!(
            detect("/a/converse", &json!({"x": 1})),
            Some(Protocol::Passthrough)
        );
        assert_eq!(
            detect("/v1/responses", &json!({"input": "hi"})),
            Some(Protocol::OpenaiResponses)
        );
        assert_eq!(
            detect("/e", &json!({"input": null})),
            Some(Protocol::OpenaiEmbeddings)
        );
        assert_eq!(
            detect("/e", &json!({"messages": "no"})),
            Some(Protocol::Passthrough)
        );
        assert_eq!(
            detect("/e", &json!({"messages": {}})),
            Some(Protocol::OpenaiChat)
        );
        assert_eq!(detect("/e", &json!([1])), Some(Protocol::Passthrough));
        // Anthropic's token counting (APISIX reads it as OpenAI chat)
        assert_eq!(
            detect("/x/v1/messages/count_tokens", &chat),
            Some(Protocol::AnthropicCountTokens)
        );
        assert!(!Protocol::AnthropicCountTokens.streams(&json!({"stream": true})));
        assert_eq!(detect("/e", &json!({})), None);
        assert_eq!(detect("/e", &json!([])), None);
        assert_eq!(detect("/e", &json!("text")), None);
    }

    #[test]
    fn stream_flag_is_the_boolean_true() {
        let p = Protocol::OpenaiChat;
        assert!(p.streams(&json!({"stream": true})));
        assert!(!p.streams(&json!({"stream": "true"})));
        assert!(!p.streams(&json!({"stream": 1})));
        assert!(!Protocol::OpenaiEmbeddings.streams(&json!({"stream": true})));
    }

    #[test]
    fn canonical_json_sorts_keys_and_writes_doubles_like_rapidjson() {
        let v: Value = serde_json::from_str(
            r#"{"model":"m","stream":true,"messages":[{"role":"user","content":"a/b é"}],"t":1.0,"big":1e300,"small":1.5e-7,"e":[],"o":{},"n":null}"#,
        )
        .unwrap();
        assert_eq!(
            canonical(&v),
            r#"{"big":1e300,"e":[],"messages":[{"content":"a/b é","role":"user"}],"model":"m","n":null,"o":{},"small":1.5e-7,"stream":true,"t":1}"#
        );
    }

    #[test]
    fn usage_from_each_protocol() {
        let openai = json!({"prompt_tokens": 7, "completion_tokens": 5,
            "prompt_tokens_details": {"cached_tokens": 2},
            "completion_tokens_details": {"reasoning_tokens": 1}});
        assert_eq!(
            Usage::of(Protocol::OpenaiChat, &openai),
            Some(Usage {
                prompt: 7,
                completion: 5,
                total: 12,
                cache_read: 2,
                cache_creation: 0,
                reasoning: 1
            })
        );
        let deepseek = json!({"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 9,
            "prompt_cache_hit_tokens": 3});
        let u = Usage::openai(&deepseek, true);
        assert_eq!((u.total, u.cache_read), (9, 3));
        let anthropic = json!({"input_tokens": 10, "output_tokens": 4,
            "cache_read_input_tokens": 2, "cache_creation_input_tokens": 1});
        assert_eq!(
            Usage::of(Protocol::AnthropicMessages, &anthropic),
            Some(Usage {
                prompt: 13,
                completion: 4,
                total: 17,
                cache_read: 2,
                cache_creation: 1,
                reasoning: 0
            })
        );
        assert_eq!(Usage::of(Protocol::Passthrough, &openai), None);
        assert_eq!(Usage::of(Protocol::OpenaiChat, &json!(3)), None);
        // Bedrock: the prompt counts the cached tokens; either cache name
        assert_eq!(
            Usage::of(
                Protocol::BedrockConverse,
                &json!({"inputTokens": 10, "outputTokens": 4, "cacheReadInputTokenCount": 3,
                        "cacheWriteInputTokens": 2})
            ),
            Some(Usage {
                prompt: 15,
                completion: 4,
                total: 19,
                cache_read: 3,
                cache_creation: 2,
                reasoning: 0
            })
        );
        assert_eq!(
            Usage::bedrock(&json!({"inputTokens": 1, "outputTokens": 1, "totalTokens": 5})).total,
            5
        );
        assert_eq!(Protocol::from_name("vertex-predict"), None);
    }

    #[test]
    fn stream_usage_merges_counts_above_zero() {
        let mut u = Usage::anthropic(&json!({"input_tokens": 9, "output_tokens": 1}));
        u.merge(&Usage::anthropic(&json!({"output_tokens": 5})));
        assert_eq!((u.prompt, u.completion, u.total), (9, 5, 14));
    }
}
