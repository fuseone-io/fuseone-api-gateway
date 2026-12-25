// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `ai-cache`, as APISIX 3.21's: answers a request that was answered
//! before from Redis, without calling the model.
//!
//! - The exact layer (L1) keys each answer by a SHA-256 of what decides it:
//!   the client's protocol and body (without `model` and `stream`, with a
//!   stream flag), and the instance's provider, model, options and
//!   overrides. The key is scoped to the route (unless shared), and to the
//!   consumer and variables when asked.
//! - The semantic layer (L2) embeds the last user messages (OpenAI chat
//!   clients only) and searches Redis's vector index (RediSearch, Redis 8 or
//!   Redis Stack) for an answer to a similar prompt, within a partition of
//!   the same scope, instance and context. A hit is copied to L1.
//!
//! Answers are captured as the client gets them (plain JSON, or a complete
//! SSE stream) and written after the response, when it was a 200 from the
//! instance picked first. Every Redis or embedding failure counts as a miss.

use super::guard::{self, is_done_event, sse_decode};
use super::provider::Instance;
use super::{AiCtx, Protocol};
use crate::lua::{cjson_decode, cjson_encode};
use crate::plugins::{
    invalid, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use crate::redis::{self, cmd, Endpoint, Node, Value as Rv};
use pingora::http::ResponseHeader;
use schemars::JsonSchema;
use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use std::collections::HashSet;
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

pub const NAME: &str = "ai-cache";
const STATUS_HEADER: &str = "X-AI-Cache-Status";
const AGE_HEADER: &str = "X-AI-Cache-Age";
const SIMILARITY_HEADER: &str = "X-AI-Cache-Similarity";
const KEY_PREFIX: &str = "ai-cache:l1:";
const OPENAI_EMBEDDINGS: &str = "https://api.openai.com/v1/embeddings";

/// What the cache did with a request, and what the write-back needs.
#[derive(Debug, Default)]
pub struct State {
    /// `HIT`, `MISS` or `BYPASS` (`X-AI-Cache-Status`).
    pub status: &'static str,
    headers: bool,
    fingerprint: Option<String>,
    key: String,
    /// The instance the fingerprint was made for.
    picked: Option<Arc<Instance>>,
    /// The prompt's vector and partition, when it was embedded.
    embedding: Option<Vec<f64>>,
    partition: String,
    /// The answer as the client gets it, until it is over the limit.
    buf: Vec<u8>,
    limit: usize,
    oversized: bool,
}

/// Keeps a copy of what the client gets of an answer the cache missed.
pub fn capture(ctx: &mut PluginCtx, chunk: &[u8]) {
    let Some(s) = ctx.ai.as_mut().and_then(|a| a.cache.as_mut()) else {
        return;
    };
    if s.status != "MISS" || s.oversized || chunk.is_empty() {
        return;
    }
    s.buf.extend_from_slice(chunk);
    if s.buf.len() > s.limit {
        s.buf = Vec::new();
        s.oversized = true;
    }
}

#[derive(Deserialize, Serialize, Default, JsonSchema)]
struct ExactConf {
    ttl: Option<i64>,
}

#[derive(Deserialize, Serialize, Default, JsonSchema)]
struct KeyConf {
    #[serde(default)]
    share_across_routes: bool,
    #[serde(default)]
    include_consumer: bool,
    #[serde(default)]
    include_vars: Vec<String>,
}

#[derive(Deserialize, JsonSchema)]
struct Bypass {
    header: String,
    equals: String,
}

#[derive(Deserialize, Serialize, Default, Clone, JsonSchema)]
struct MatchConf {
    message_countback: Option<i64>,
    ignore_system_prompts: Option<bool>,
    ignore_assistant_prompts: Option<bool>,
    ignore_tool_prompts: Option<bool>,
}

#[derive(Deserialize, JsonSchema)]
struct EmbeddingService {
    endpoint: Option<String>,
    model: Option<String>,
    api_key: Option<String>,
    dimensions: Option<i64>,
    #[serde(default = "yes")]
    ssl_verify: bool,
    timeout: Option<u64>,
}

#[derive(Deserialize, JsonSchema)]
struct SemanticConf {
    similarity_threshold: Option<f64>,
    top_k: Option<i64>,
    #[schemars(extend("enum" = ["cosine"]))]
    distance_metric: Option<String>,
    ttl: Option<i64>,
    #[serde(rename = "match", default)]
    matching: MatchConf,
    // default: absent, as for any Option; it keeps the field optional in the schema
    #[serde(default)]
    #[schemars(schema_with = "embedding_schema")]
    embedding: Option<Map<String, Value>>,
    #[serde(default)]
    #[schemars(schema_with = "vector_search_schema")]
    vector_search: Option<Value>,
}

/// `semantic.embedding`: one service, OpenAI or Azure OpenAI.
fn embedding_schema(g: &mut schemars::SchemaGenerator) -> schemars::Schema {
    let service = g.subschema_for::<EmbeddingService>();
    schemars::json_schema!({
        "type": "object",
        "properties": {"openai": service, "azure_openai": service},
        "minProperties": 1,
        "maxProperties": 1
    })
}

/// `semantic.vector_search`: the Redis index.
fn vector_search_schema(_: &mut schemars::SchemaGenerator) -> schemars::Schema {
    schemars::json_schema!({
        "type": "object",
        "properties": {
            "redis": {
                "type": "object",
                "properties": {"index": {"type": "string", "default": "ai-cache"}}
            }
        },
        "required": ["redis"]
    })
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[serde(default)]
    exact: ExactConf,
    #[serde(default)]
    cache_key: KeyConf,
    max_cache_body_size: Option<i64>,
    #[serde(default = "yes")]
    cache_headers: bool,
    #[serde(default = "skip")]
    #[schemars(extend("enum" = ["skip", "warn", "error"]))]
    fail_mode: String,
    bypass_on: Option<Vec<Bypass>>,
    #[serde(default = "redis_policy")]
    #[schemars(extend("enum" = ["redis"]))]
    policy: String,
    #[schemars(extend("items" = {"type": "string", "enum": ["exact", "semantic"]}, "default" = ["exact"]))]
    layers: Option<Vec<String>>,
    semantic: Option<SemanticConf>,
    #[schemars(required)]
    redis_host: Option<String>,
    redis_port: Option<u16>,
    redis_username: Option<String>,
    redis_password: Option<String>,
    redis_database: Option<u32>,
    redis_timeout: Option<u64>,
    #[serde(default)]
    redis_ssl: bool,
    #[serde(default)]
    redis_ssl_verify: bool,
    redis_server_name: Option<String>,
    redis_keepalive_timeout: Option<u64>,
    redis_keepalive_pool: Option<usize>,
}

fn yes() -> bool {
    true
}
fn skip() -> String {
    "skip".into()
}
fn redis_policy() -> String {
    "redis".into()
}

/// The embeddings service of the semantic layer.
struct Embedder {
    provider: &'static str,
    url: String,
    model: Option<String>,
    key: String,
    dimensions: Option<i64>,
    client: reqwest::Client,
}

impl Embedder {
    /// The first vector of the service's answer to `text`.
    async fn embed(&self, text: &str) -> Result<Vec<f64>, String> {
        let mut req = Map::new();
        if let Some(m) = &self.model {
            req.insert("model".into(), m.clone().into());
        }
        req.insert("input".into(), text.into());
        if let Some(d) = self.dimensions {
            req.insert("dimensions".into(), d.into());
        }
        let mut rb = self
            .client
            .post(&self.url)
            .header("content-type", "application/json");
        rb = if self.provider == "openai" {
            rb.header("authorization", format!("Bearer {}", self.key))
        } else {
            rb.header("api-key", &self.key)
        };
        let resp = rb
            .body(cjson_encode(&Value::Object(req)))
            .send()
            .await
            .map_err(|e| format!("embeddings request failed: {e}"))?;
        let status = resp.status().as_u16();
        let body = resp
            .bytes()
            .await
            .map_err(|e| format!("embeddings request failed: {e}"))?;
        if status != 200 {
            return Err(format!("embeddings endpoint returned {status}"));
        }
        cjson_decode(&body)
            .as_ref()
            .and_then(|v| v.get("data")?.get(0)?.get("embedding")?.as_array().cloned())
            .map(|a| a.iter().filter_map(Value::as_f64).collect())
            .ok_or_else(|| "malformed embeddings response".to_string())
    }

    /// Which service and model made a vector: indexes of other services
    /// are kept apart.
    fn identity(&self) -> String {
        let dims = self.dimensions.map(|d| d.to_string()).unwrap_or_default();
        let repr = format!(
            "{}|{}|{}|{}",
            self.provider,
            self.model.as_deref().unwrap_or(""),
            self.url,
            dims
        );
        crate::cloud::sha256_hex(repr.as_bytes())[..16].to_string()
    }
}

struct Semantic {
    threshold: f64,
    top_k: i64,
    ttl: i64,
    matching: MatchConf,
    index: String,
    embedder: Embedder,
}

struct Shared {
    node: Arc<Node>,
    target: String,
    ttl: i64,
    key: KeyConf,
    limit: usize,
    headers: bool,
    fail_mode: String,
    bypass_on: Vec<Bypass>,
    semantic: Option<Semantic>,
}

/// `ai-cache`.
pub struct AiCache {
    shared: Arc<Shared>,
}

fn embedder(emb: Map<String, Value>) -> Result<Embedder, BuildError> {
    if emb.len() != 1 || !(emb.contains_key("openai") || emb.contains_key("azure_openai")) {
        return Err(invalid(
            NAME,
            "semantic.embedding: value should match only one schema, but matches none",
        ));
    }
    let (provider, raw) = match emb.get("openai") {
        Some(c) => ("openai", c),
        None => ("azure_openai", &emb["azure_openai"]),
    };
    let c: EmbeddingService = serde_json::from_value(raw.clone())
        .map_err(|e| invalid(NAME, format!("semantic.embedding.{provider}: {e}")))?;
    let need = |v: Option<String>, what: &str| {
        v.ok_or_else(|| {
            invalid(
                NAME,
                format!("semantic.embedding.{provider}: property \"{what}\" is required"),
            )
        })
    };
    let key = need(c.api_key, "api_key")?;
    let (url, model) = if provider == "openai" {
        let model = need(c.model, "model")?;
        (
            c.endpoint.unwrap_or_else(|| OPENAI_EMBEDDINGS.into()),
            Some(model),
        )
    } else {
        (need(c.endpoint, "endpoint")?, None)
    };
    if c.dimensions.is_some_and(|d| d < 1) || c.timeout.is_some_and(|t| t < 1) {
        return Err(invalid(
            NAME,
            format!("semantic.embedding.{provider}: out of range"),
        ));
    }
    let client = reqwest::Client::builder()
        .timeout(Duration::from_millis(c.timeout.unwrap_or(5000)))
        .danger_accept_invalid_certs(!c.ssl_verify)
        .build()
        .map_err(|e| invalid(NAME, e))?;
    Ok(Embedder {
        provider,
        url,
        model,
        key,
        dimensions: c.dimensions,
        client,
    })
}

impl AiCache {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = crate::plugins::parse(NAME, conf)?;
        if c.policy != "redis" {
            return Err(invalid(
                NAME,
                "property \"policy\" validation failed: matches none of the enum values",
            ));
        }
        if !guard::fail_mode(&c.fail_mode) {
            return Err(invalid(NAME, format!("unknown fail_mode {}", c.fail_mode)));
        }
        let layers = c.layers.unwrap_or_else(|| vec!["exact".into()]);
        if layers.is_empty()
            || !layers.iter().any(|l| l == "exact")
            || layers.iter().any(|l| l != "exact" && l != "semantic")
            || layers.iter().collect::<HashSet<_>>().len() != layers.len()
        {
            return Err(invalid(NAME, "property \"layers\" validation failed: must contain \"exact\", and only \"exact\" and \"semantic\" once each"));
        }
        let semantic_on = layers.iter().any(|l| l == "semantic");
        if semantic_on && c.semantic.is_none() {
            return Err(invalid(
                NAME,
                "property \"semantic\" is required when layers has \"semantic\"",
            ));
        }
        if c.exact.ttl.is_some_and(|t| t < 1) || c.max_cache_body_size.is_some_and(|m| m < 0) {
            return Err(invalid(NAME, "property validation failed: out of range"));
        }
        if c.bypass_on
            .as_ref()
            .is_some_and(|b| b.is_empty() || b.iter().any(|r| r.header.is_empty()))
        {
            return Err(invalid(NAME, "property \"bypass_on\" validation failed"));
        }
        let host = c
            .redis_host
            .as_deref()
            .filter(|h| !h.is_empty())
            .ok_or_else(|| invalid(NAME, "property \"redis_host\" is required"))?;
        if c.redis_keepalive_timeout.is_some_and(|t| t < 1000) {
            return Err(invalid(NAME, "redis_keepalive_timeout must be >= 1000"));
        }
        let port = c.redis_port.unwrap_or(6379);
        let database = c.redis_database.unwrap_or(0);
        let mut ep = Endpoint::new(host, port);
        ep.username = c.redis_username.clone();
        ep.password = c.redis_password.clone();
        ep.database = database;
        ep.timeout = Duration::from_millis(c.redis_timeout.unwrap_or(1000));
        ep.keepalive = Duration::from_millis(c.redis_keepalive_timeout.unwrap_or(10_000));
        ep.pool_size = c.redis_keepalive_pool.unwrap_or(100);
        ep.tls = c.redis_ssl.then(|| redis::Tls {
            verify: c.redis_ssl_verify,
            server_name: c.redis_server_name.clone(),
        });
        let semantic = match c.semantic {
            Some(s) => {
                if s.distance_metric.as_deref().is_some_and(|m| m != "cosine")
                    || s.similarity_threshold
                        .is_some_and(|t| !(0.0..=1.0).contains(&t))
                    || s.top_k.is_some_and(|k| k < 1)
                    || s.ttl.is_some_and(|t| t < 1)
                    || s.matching.message_countback.is_some_and(|n| n < 1)
                {
                    return Err(invalid(
                        NAME,
                        "property \"semantic\" validation failed: out of range",
                    ));
                }
                let emb = s
                    .embedding
                    .ok_or_else(|| invalid(NAME, "semantic: property \"embedding\" is required"))?;
                let vs = s.vector_search.ok_or_else(|| {
                    invalid(NAME, "semantic: property \"vector_search\" is required")
                })?;
                let index = match vs.get("redis") {
                    Some(r) => r
                        .get("index")
                        .and_then(Value::as_str)
                        .unwrap_or("ai-cache")
                        .to_string(),
                    None => {
                        return Err(invalid(
                            NAME,
                            "semantic.vector_search: property \"redis\" is required",
                        ))
                    }
                };
                if !semantic_on {
                    log::warn!("ai-cache: 'semantic' is configured but not listed in 'layers'; the semantic (L2) cache is inactive");
                }
                Some(Semantic {
                    threshold: s.similarity_threshold.unwrap_or(0.95),
                    top_k: s.top_k.unwrap_or(1),
                    ttl: s.ttl.unwrap_or(86400),
                    matching: s.matching,
                    index,
                    embedder: embedder(emb)?,
                })
            }
            None => None,
        };
        Ok(AiCache {
            shared: Arc::new(Shared {
                node: redis::node(ep),
                target: format!("{host}#{port}#{database}"),
                ttl: c.exact.ttl.unwrap_or(3600),
                key: c.cache_key,
                limit: c.max_cache_body_size.unwrap_or(1_048_576) as usize,
                headers: c.cache_headers,
                fail_mode: c.fail_mode,
                bypass_on: c.bypass_on.unwrap_or_default(),
                semantic: semantic.filter(|_| semantic_on),
            }),
        })
    }
}

// ------------------------------------------------------------------ keys

/// `%`, `:` and `=` escaped in a key part.
fn esc(v: &str) -> String {
    v.replace('%', "%25")
        .replace(':', "%3A")
        .replace('=', "%3D")
}

/// The part of keys that scopes them: route, consumer, variables.
fn scope(k: &KeyConf, req: &RequestInfo, ctx: &PluginCtx) -> String {
    let mut parts = Vec::new();
    if !k.share_across_routes {
        parts.push(format!("route={}", esc(req.route_id)));
    }
    if k.include_consumer {
        parts.push(format!(
            "consumer={}",
            esc(ctx.consumer_name().unwrap_or(""))
        ));
    }
    for name in &k.include_vars {
        let v = crate::vars::get(name, req, ctx).unwrap_or_default();
        parts.push(format!("{name}={}", esc(&v)));
    }
    if parts.is_empty() {
        "shared".into()
    } else {
        parts.join(":")
    }
}

/// What decides an answer, as JSON with sorted keys: the client's
/// protocol, body and stream flag, and the instance. `messages` replaces the
/// body's, for the semantic partition (absent: no messages).
fn repr(
    protocol: Option<Protocol>,
    stream: bool,
    body: &Value,
    inst: &Instance,
    req: &RequestInfo,
    messages: Option<&[Value]>,
    with_messages: bool,
) -> String {
    let mut params = Map::new();
    if let Value::Object(b) = body {
        for (k, v) in b {
            if k != "messages" && k != "model" && k != "stream" {
                params.insert(k.clone(), v.clone());
            }
        }
    }
    params.insert("stream".into(), stream.into());
    let mut client = json!({
        "protocol": protocol.map(|p| p.name()).unwrap_or(""),
        "params": params,
    });
    if with_messages {
        client["messages"] = match messages {
            Some(m) => Value::Array(m.to_vec()),
            None => body.get("messages").cloned().unwrap_or(Value::Null),
        };
    }
    if protocol == Some(Protocol::Passthrough) {
        client["method"] = req.method.into();
        client["uri"] = req.path.into();
        client["args"] = req.query.unwrap_or("").into();
    }
    let model = inst
        .options
        .get("model")
        .cloned()
        .or_else(|| body.get("model").cloned())
        .unwrap_or_else(|| "".into());
    let effective = json!({
        "provider": inst.provider.name,
        "model": model,
        "options": inst.options,
        "max_tokens": inst.max_tokens,
        "request_body": inst.request_body,
        "force": inst.force,
        "endpoint": inst.endpoint.as_ref().map(|e| format!("{e:?}")),
    });
    // serde_json's maps are sorted: the encoding is canonical
    json!({"client": client, "effective": effective}).to_string()
}

// -------------------------------------------------------------- semantic

fn text_of(content: Option<&Value>) -> String {
    match content {
        Some(Value::String(s)) => s.clone(),
        Some(Value::Array(blocks)) => blocks
            .iter()
            .filter(|b| b.get("type").and_then(Value::as_str) == Some("text"))
            .filter_map(|b| b.get("text")?.as_str())
            .collect::<Vec<_>>()
            .join("\n"),
        _ => String::new(),
    }
}

/// The indexes of the messages embedded: the last `message_countback` of
/// those whose role is not ignored.
fn window(messages: &[Value], m: &MatchConf) -> Vec<usize> {
    let kept: Vec<usize> = messages
        .iter()
        .enumerate()
        .filter(|(_, msg)| {
            let role = msg.get("role").and_then(Value::as_str).unwrap_or("");
            !((role == "system" && m.ignore_system_prompts != Some(false))
                || (role == "assistant" && m.ignore_assistant_prompts != Some(false))
                || (role == "tool" && m.ignore_tool_prompts != Some(false)))
        })
        .map(|(i, _)| i)
        .collect();
    let back = m.message_countback.unwrap_or(1).max(1) as usize;
    kept[kept.len().saturating_sub(back)..].to_vec()
}

fn embed_text(messages: &[Value], m: &MatchConf) -> String {
    window(messages, m)
        .into_iter()
        .map(|i| text_of(messages[i].get("content")))
        .filter(|t| !t.is_empty())
        .collect::<Vec<_>>()
        .join("\n")
}

/// The messages outside the window: they decide the answer too.
fn context(messages: &[Value], m: &MatchConf) -> Vec<Value> {
    let w: HashSet<usize> = window(messages, m).into_iter().collect();
    messages
        .iter()
        .enumerate()
        .filter(|(i, _)| !w.contains(i))
        .map(|(_, v)| v.clone())
        .collect()
}

/// Images, files, tool calls: not in the vector, so never matched by it.
fn has_nontext(body: &Value) -> bool {
    let nonempty = |v: Option<&Value>| match v {
        Some(Value::Array(a)) => !a.is_empty(),
        Some(Value::Object(o)) => !o.is_empty(),
        _ => false,
    };
    let nontext = |b: &Value| b.is_object() && b.get("type").is_some_and(|t| t != "text");
    body.get("messages")
        .and_then(Value::as_array)
        .is_some_and(|msgs| {
            msgs.iter().any(|m| {
                nonempty(m.get("tool_calls"))
                    || nonempty(m.get("function_call"))
                    || match m.get("content") {
                        Some(c @ Value::Object(_)) => nontext(c),
                        Some(Value::Array(blocks)) => blocks.iter().any(nontext),
                        _ => false,
                    }
            })
        })
}

fn pack_f32(v: &[f64]) -> Vec<u8> {
    v.iter().flat_map(|x| (*x as f32).to_le_bytes()).collect()
}

fn ensured() -> &'static Mutex<HashSet<String>> {
    static E: OnceLock<Mutex<HashSet<String>>> = OnceLock::new();
    E.get_or_init(Default::default)
}

impl Shared {
    fn index_name(&self, s: &Semantic, dim: usize) -> String {
        format!("{}:idx:{}:{dim}", s.index, s.embedder.identity())
    }
    fn l2_prefix(&self, s: &Semantic, dim: usize) -> String {
        format!("{}:l2:{}:{dim}:", s.index, s.embedder.identity())
    }

    /// Creates the vector index once per server and index.
    async fn ensure_index(&self, s: &Semantic, dim: usize) -> Result<(), String> {
        let index = self.index_name(s, dim);
        let memo = format!("{}|{index}", self.target);
        if ensured().lock().unwrap().contains(&memo) {
            return Ok(());
        }
        let prefix = self.l2_prefix(s, dim);
        let dim = dim.to_string();
        let r = self
            .node
            .query(cmd([
                "FT.CREATE",
                &index,
                "ON",
                "HASH",
                "PREFIX",
                "1",
                &prefix,
                "SCHEMA",
                "partition",
                "TAG",
                "embedding",
                "VECTOR",
                "HNSW",
                "6",
                "TYPE",
                "FLOAT32",
                "DIM",
                &dim,
                "DISTANCE_METRIC",
                "COSINE",
            ]))
            .await;
        match r {
            Ok(_) => {}
            Err(redis::Error::Server(e)) if e.contains("Index already exists") => {}
            Err(e) => return Err(e.to_string()),
        }
        ensured().lock().unwrap().insert(memo);
        Ok(())
    }

    /// The nearest answer in the partition, if similar enough.
    async fn search(&self, s: &Semantic, partition: &str, vec: &[f64]) -> Option<Hit> {
        if let Err(e) = self.ensure_index(s, vec.len()).await {
            log::warn!("ai-cache: ensure_index failed, fail-open as MISS: {e}");
            return None;
        }
        let index = self.index_name(s, vec.len());
        let query = format!(
            "(@partition:{{{partition}}})=>[KNN {} @embedding $vec AS __score]",
            s.top_k
        );
        let mut c = cmd(["FT.SEARCH", &index, &query, "PARAMS", "2", "vec"]);
        c.push(pack_f32(vec));
        c.extend(cmd([
            "RETURN",
            "4",
            "__score",
            "response",
            "created_at",
            "format",
            "SORTBY",
            "__score",
            "DIALECT",
            "2",
        ]));
        let reply = match self.node.query(c).await {
            Ok(r) => r,
            Err(e) => {
                ensured()
                    .lock()
                    .unwrap()
                    .remove(&format!("{}|{index}", self.target));
                log::warn!("ai-cache: knn search failed, fail-open as MISS: {e}");
                return None;
            }
        };
        let hit = parse_knn(&reply)?;
        let similarity = 1.0 - hit.distance;
        (similarity >= s.threshold).then_some(Hit {
            similarity: Some(similarity),
            ..hit
        })
    }
}

#[derive(Debug, PartialEq)]
struct Hit {
    body: String,
    created_at: Option<i64>,
    format: Option<String>,
    distance: f64,
    similarity: Option<f64>,
}

fn text(v: &Rv) -> Option<String> {
    match v {
        Rv::Bulk(b) => Some(String::from_utf8_lossy(b).into_owned()),
        Rv::Status(s) => Some(s.clone()),
        Rv::Int(n) => Some(n.to_string()),
        _ => None,
    }
}

/// The first document of an FT.SEARCH reply:
/// `[total, key, [field, value, ...], ...]`.
fn parse_knn(reply: &Rv) -> Option<Hit> {
    let Rv::Array(items) = reply else { return None };
    if items.first().and_then(Rv::as_i64).unwrap_or(0) < 1 {
        return None;
    }
    let Some(Rv::Array(fields)) = items.get(2) else {
        return None;
    };
    let (mut body, mut distance, mut created_at, mut format) = (None, None, None, None);
    for pair in fields.chunks(2) {
        let (Some(k), Some(v)) = (pair.first().and_then(text), pair.get(1).and_then(text)) else {
            continue;
        };
        match k.as_str() {
            "__score" => distance = v.trim().parse::<f64>().ok(),
            "response" => body = Some(v),
            "created_at" => created_at = v.trim().parse::<f64>().ok().map(|n| n as i64),
            "format" => format = Some(v),
            _ => {}
        }
    }
    Some(Hit {
        body: body?,
        created_at,
        format,
        distance: distance?,
        similarity: None,
    })
}

// ------------------------------------------------------------ answers

fn now() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_secs() as i64)
}

/// The L1 value: the answer, when it was made, and how it is framed.
fn envelope(body: &str, created_at: i64, format: &str) -> String {
    cjson_encode(&json!({"body": body, "created_at": created_at, "format": format}))
}

fn looks_like_sse(body: &[u8]) -> bool {
    let s = String::from_utf8_lossy(body);
    let t = s.trim_start();
    ["data:", "event:", ":", "id:", "retry:"]
        .iter()
        .any(|p| t.starts_with(p))
}

/// A stream ends with a blank line and the protocol's last event.
fn stream_completed(protocol: Option<Protocol>, body: &[u8]) -> bool {
    let Some(p) = protocol else { return false };
    let tail = &body[body.len().saturating_sub(256)..];
    let tail = String::from_utf8_lossy(tail);
    let t = tail.trim_end_matches([' ', '\t', '\r', '\n']);
    let ws = &tail[t.len()..];
    if !(ws.starts_with("\n\n") || ws.starts_with("\r\n\r\n") || tail.ends_with("\n\n")) {
        // the blank line may be followed by whitespace only
        if !tail.contains("\n\n") || !tail[tail.rfind("\n\n").unwrap()..].trim().is_empty() {
            return false;
        }
    }
    sse_decode(body)
        .last()
        .is_some_and(|e| is_done_event(guard::helpers(p), e))
}

/// How an answer is stored: `json`, `sse`, or not at all.
fn capture_format(ai: &AiCtx, body: &[u8]) -> Option<&'static str> {
    if !ai.stream {
        return (!looks_like_sse(body)).then_some("json");
    }
    stream_completed(ai.client_protocol, body).then_some("sse")
}

/// Bedrock streams come as AWS event stream frames: never stored.
fn capturable(inst: &Instance) -> bool {
    !inst.provider.aws
}

fn hit_reply(
    s: &Shared,
    body: String,
    created_at: Option<i64>,
    format: Option<&str>,
    similarity: Option<f64>,
) -> Reply {
    let mut headers = Vec::new();
    if s.headers {
        headers.push((STATUS_HEADER.to_string(), "HIT".to_string()));
        let age = (now() - created_at.unwrap_or_else(now)).max(0);
        headers.push((AGE_HEADER.to_string(), age.to_string()));
        if let Some(sim) = similarity {
            headers.push((SIMILARITY_HEADER.to_string(), format!("{sim:.4}")));
        }
    }
    let ct = if format == Some("sse") {
        "text/event-stream"
    } else {
        "application/json"
    };
    headers.push(("content-type".to_string(), ct.to_string()));
    Reply {
        status: 200,
        headers,
        body,
    }
}

impl Shared {
    async fn lookup_l1(&self, key: &str) -> Result<Option<Value>, redis::Error> {
        match self.node.query(cmd(["GET", key])).await? {
            Rv::Bulk(b) => {
                let entry =
                    cjson_decode(&b).filter(|e| e.get("body").is_some_and(Value::is_string));
                if entry.is_none() {
                    log::warn!("ai-cache: discarding malformed cache entry for {key}");
                }
                Ok(entry)
            }
            _ => Ok(None),
        }
    }

    /// Writes an answer to L1, and to L2 when its prompt was embedded.
    async fn write(
        &self,
        key: String,
        body: String,
        format: &'static str,
        l2: Option<(String, String, Vec<f64>)>,
    ) {
        let at = now();
        let ttl = self.ttl.to_string();
        if let Err(e) = self
            .node
            .query(cmd(["SET", &key, &envelope(&body, at, format), "EX", &ttl]))
            .await
        {
            log::warn!("ai-cache: cache write failed: {e}");
            return;
        }
        let (Some(s), Some((partition, fingerprint, vec))) = (&self.semantic, l2) else {
            return;
        };
        if let Err(e) = self.ensure_index(s, vec.len()).await {
            log::warn!("ai-cache: ensure_index on write failed: {e}");
            return;
        }
        let doc = format!("{}{partition}:{fingerprint}", self.l2_prefix(s, vec.len()));
        let mut hset = cmd(["HSET", &doc, "partition", &partition, "embedding"]);
        hset.push(pack_f32(&vec));
        hset.extend(cmd([
            "response",
            &body,
            "created_at",
            &at.to_string(),
            "format",
            format,
        ]));
        let expire = cmd(["EXPIRE", &doc, &s.ttl.to_string()]);
        match self.node.pipeline(vec![hset, expire]).await {
            Ok(replies) => {
                if let Some(Rv::Error(e)) = replies.iter().find(|r| matches!(r, Rv::Error(_))) {
                    log::warn!("ai-cache: L2 upsert failed: {e}");
                }
            }
            Err(e) => log::warn!("ai-cache: L2 upsert failed: {e}"),
        }
    }

    async fn access(&self, req: &RequestInfo<'_>, ctx: &mut PluginCtx) -> Outcome {
        let mut state = State {
            headers: self.headers,
            limit: self.limit,
            ..Default::default()
        };
        let picked = ctx.ai.as_ref().and_then(|a| a.picked.clone());
        let Some(inst) = picked else {
            if let Some(r) = guard::unsupported(
                &self.fail_mode,
                NAME,
                "no ai instance picked (request did not pass through ai-proxy/ai-proxy-multi)",
                500,
                "ai-cache must be used with the ai-proxy or ai-proxy-multi plugin",
            ) {
                return Outcome::Reply(r);
            }
            state.status = "BYPASS";
            return self.keep(ctx, state);
        };
        let (protocol, stream) = ctx
            .ai
            .as_ref()
            .map_or((None, false), |a| (a.client_protocol, a.stream));
        if stream && !capturable(&inst) {
            state.status = "BYPASS";
            return self.keep(ctx, state);
        }
        if self
            .bypass_on
            .iter()
            .any(|b| req.header(&b.header) == Some(b.equals.as_str()))
        {
            state.status = "BYPASS";
            return self.keep(ctx, state);
        }
        let body = match ctx.body(usize::MAX) {
            Ok(Some(b)) => cjson_decode(b),
            _ => None,
        };
        let Some(body) = body else {
            log::warn!("ai-cache: cannot read request body, bypassing");
            state.status = "BYPASS";
            return self.keep(ctx, state);
        };
        let scope = scope(&self.key, req, ctx);
        let fingerprint = crate::cloud::sha256_hex(
            repr(protocol, stream, &body, &inst, req, None, true).as_bytes(),
        );
        state.key = format!("{KEY_PREFIX}{scope}:{fingerprint}");
        state.fingerprint = Some(fingerprint.clone());
        state.picked = Some(inst.clone());
        state.status = "MISS";
        match self.lookup_l1(&state.key).await {
            Err(e) => {
                log::warn!("ai-cache: L1 lookup failed, fail-open as MISS: {e}");
                return self.keep(ctx, state);
            }
            Ok(Some(entry)) => {
                state.status = "HIT";
                let reply = hit_reply(
                    self,
                    entry["body"].as_str().unwrap_or_default().to_string(),
                    entry
                        .get("created_at")
                        .and_then(Value::as_f64)
                        .map(|n| n as i64),
                    entry.get("format").and_then(Value::as_str),
                    None,
                );
                self.keep(ctx, state);
                return Outcome::Reply(reply);
            }
            Ok(None) => {}
        }
        let Some(s) = &self.semantic else {
            return self.keep(ctx, state);
        };
        if protocol != Some(Protocol::OpenaiChat) || has_nontext(&body) {
            return self.keep(ctx, state);
        }
        let messages: Vec<Value> = body
            .get("messages")
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        let text = embed_text(&messages, &s.matching);
        if text.is_empty() {
            return self.keep(ctx, state);
        }
        let vec = match s.embedder.embed(&text).await {
            Ok(v) if !v.is_empty() => v,
            Ok(_) => return self.keep(ctx, state),
            Err(e) => {
                log::warn!("ai-cache: embedding failed, fail-open as MISS: {e}");
                return self.keep(ctx, state);
            }
        };
        let ctx_msgs = context(&messages, &s.matching);
        let part_repr = repr(
            protocol,
            stream,
            &body,
            &inst,
            req,
            (!ctx_msgs.is_empty()).then_some(&ctx_msgs[..]),
            !ctx_msgs.is_empty(),
        );
        state.partition = crate::cloud::sha256_hex(format!("{scope}|{part_repr}").as_bytes());
        if let Some(hit) = self.search(s, &state.partition, &vec).await {
            let backfill = envelope(
                &hit.body,
                hit.created_at.unwrap_or_else(now),
                hit.format.as_deref().unwrap_or("json"),
            );
            if let Err(e) = self
                .node
                .query(cmd([
                    "SET",
                    &state.key,
                    &backfill,
                    "EX",
                    &self.ttl.to_string(),
                ]))
                .await
            {
                log::warn!("ai-cache: L1 backfill SET failed: {e}");
            }
            state.status = "HIT";
            let reply = hit_reply(
                self,
                hit.body,
                hit.created_at,
                hit.format.as_deref(),
                hit.similarity,
            );
            self.keep(ctx, state);
            return Outcome::Reply(reply);
        }
        state.embedding = Some(vec);
        self.keep(ctx, state)
    }

    fn keep(&self, ctx: &mut PluginCtx, state: State) -> Outcome {
        ctx.ai.get_or_insert_with(Default::default).cache = Some(Box::new(state));
        Outcome::Continue
    }
}

impl Plugin for AiCache {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        1035
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        Outcome::Continue
    }
    fn is_io(&self) -> bool {
        true
    }
    fn access_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
        _: &'a Consumers,
    ) -> IoFuture<'a> {
        Box::pin(async move { self.shared.access(req, ctx).await })
    }
    fn on_response(&self) -> bool {
        true
    }
    fn header_filter(
        &self,
        _: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) -> Option<usize> {
        if let Some(s) = ctx.ai.as_ref().and_then(|a| a.cache.as_ref()) {
            if s.headers && !s.status.is_empty() {
                let _ = resp.insert_header(STATUS_HEADER, s.status);
            }
        }
        None
    }
    fn log(&self, _: &RequestInfo, ctx: &mut PluginCtx) {
        let status = ctx.served.as_ref().map_or(0, |s| s.status);
        let Some(ai) = ctx.ai.as_mut() else { return };
        let Some(mut state) = ai.cache.take() else {
            return;
        };
        if state.status != "MISS" || state.fingerprint.is_none() || state.oversized {
            return;
        }
        // an answer of a fallback instance is not the picked one's
        let same = match (&state.picked, &ai.picked) {
            (Some(a), Some(b)) => Arc::ptr_eq(a, b),
            _ => false,
        };
        if !same || status != 200 || ai.aborted || state.buf.is_empty() {
            return;
        }
        let Some(format) = capture_format(ai, &state.buf) else {
            return;
        };
        let body = String::from_utf8_lossy(&std::mem::take(&mut state.buf)).into_owned();
        let l2 = state.embedding.take().map(|v| {
            (
                state.partition.clone(),
                state.fingerprint.clone().unwrap_or_default(),
                v,
            )
        });
        let shared = self.shared.clone();
        let key = state.key.clone();
        tokio::spawn(async move { shared.write(key, body, format, l2).await });
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, Req};
    use crate::redis::fake::{bulk, server};

    fn inst() -> Arc<Instance> {
        let c: super::super::provider::InstanceConf = serde_json::from_value(json!({
            "provider": "openai", "auth": {"header": {"Authorization": "Bearer k"}},
            "options": {"model": "gpt-4.1"}
        }))
        .unwrap();
        Arc::new(Instance::from_conf("ai-proxy", c, "ai-proxy-openai".into()).unwrap())
    }

    fn chat_ctx(text: &str, stream: bool) -> PluginCtx {
        let body = json!({"model": "m", "stream": stream, "messages": [{"role": "user", "content": text}]}).to_string();
        let mut ctx = PluginCtx {
            request_body: Some(crate::plugins::RequestBody {
                data: bytes::Bytes::from(body.clone()),
                complete: true,
                declared: Some(body.len() as u64),
            }),
            ..Default::default()
        };
        let a = ctx.ai.get_or_insert_with(Default::default);
        a.instance = "ai-proxy-openai".into();
        a.picked = Some(inst());
        a.client_protocol = Some(Protocol::OpenaiChat);
        a.stream = stream;
        ctx
    }

    fn plugin(port: u16, extra: Value) -> AiCache {
        let mut conf = json!({"redis_host": "127.0.0.1", "redis_port": port});
        for (k, v) in extra.as_object().unwrap() {
            conf[k] = v.clone();
        }
        AiCache::from_conf(&conf).unwrap()
    }

    fn access(p: &AiCache, req: &Req, ctx: &mut PluginCtx) -> Outcome {
        block_on(async { p.access_io(&req.info(), ctx, &Consumers::default()).await })
    }

    fn status(ctx: &PluginCtx) -> &'static str {
        ctx.ai.as_ref().unwrap().cache.as_ref().unwrap().status
    }

    #[test]
    fn a_stored_answer_is_served_with_its_age() {
        let entry = envelope(r#"{"answer":1}"#, now() - 5, "json");
        let (_, port, seen) = server(move |c| match c[0].as_str() {
            "GET" => bulk(&entry),
            _ => "+OK\r\n".into(),
        });
        let p = plugin(port, json!({}));
        let mut ctx = chat_ctx("hi", false);
        let Outcome::Reply(r) = access(&p, &Req::get("/chat").method("POST"), &mut ctx) else {
            panic!("no hit")
        };
        assert_eq!(r.status, 200);
        assert_eq!(r.body, r#"{"answer":1}"#);
        let h = |k: &str| {
            r.headers
                .iter()
                .find(|(n, _)| n == k)
                .map(|(_, v)| v.clone())
        };
        assert_eq!(h(STATUS_HEADER).as_deref(), Some("HIT"));
        assert!(matches!(h(AGE_HEADER).as_deref(), Some("5" | "6")));
        assert_eq!(h("content-type").as_deref(), Some("application/json"));
        let key = &seen.lock().unwrap()[0][1];
        assert!(key.starts_with("ai-cache:l1:route=r1:"), "{key}");
    }

    #[test]
    fn misses_are_written_after_a_complete_answer() {
        let (_, port, seen) = server(|c| match c[0].as_str() {
            "GET" => "$-1\r\n".into(),
            _ => "+OK\r\n".into(),
        });
        let p = plugin(port, json!({"exact": {"ttl": 60}}));
        let mut ctx = chat_ctx("hi", false);
        assert_eq!(
            access(&p, &Req::get("/chat").method("POST"), &mut ctx),
            Outcome::Continue
        );
        assert_eq!(status(&ctx), "MISS");
        capture(&mut ctx, br#"{"choices":[]}"#);
        let state = ctx.ai.as_mut().unwrap().cache.take().unwrap();
        block_on(p.shared.write(
            state.key.clone(),
            String::from_utf8(state.buf).unwrap(),
            "json",
            None,
        ));
        let seen = seen.lock().unwrap();
        let set = seen.iter().find(|c| c[0] == "SET").unwrap();
        assert_eq!(set[1], state.key);
        assert_eq!(&set[3..], ["EX", "60"]);
        let stored: Value = serde_json::from_str(&set[2]).unwrap();
        assert_eq!(stored["body"], r#"{"choices":[]}"#);
        assert_eq!(stored["format"], "json");
    }

    #[test]
    fn answers_over_the_limit_are_dropped() {
        let (_, port, _) = server(|_| "$-1\r\n".into());
        let p = plugin(port, json!({"max_cache_body_size": 4}));
        let mut ctx = chat_ctx("hi", false);
        access(&p, &Req::get("/chat").method("POST"), &mut ctx);
        capture(&mut ctx, b"12345");
        let s = ctx.ai.as_ref().unwrap().cache.as_ref().unwrap();
        assert!(s.oversized && s.buf.is_empty());
    }

    #[test]
    fn bypasses_and_failures() {
        let (_, port, seen) = server(|_| "$-1\r\n".into());
        let p = plugin(
            port,
            json!({"bypass_on": [{"header": "x-no-cache", "equals": "1"}]}),
        );
        let mut ctx = chat_ctx("hi", false);
        let req = Req::get("/chat").method("POST").header("x-no-cache", "1");
        assert_eq!(access(&p, &req, &mut ctx), Outcome::Continue);
        assert_eq!(status(&ctx), "BYPASS");
        assert!(seen.lock().unwrap().is_empty());
        // no instance: skipped, or refused with fail_mode error
        let mut bare = PluginCtx::default();
        access(&p, &Req::get("/chat"), &mut bare);
        assert_eq!(status(&bare), "BYPASS");
        let strict = plugin(port, json!({"fail_mode": "error"}));
        let Outcome::Reply(r) = access(&strict, &Req::get("/chat"), &mut PluginCtx::default())
        else {
            panic!()
        };
        assert_eq!(r.status, 500);
        // Redis down: a miss
        let down = plugin(1, json!({}));
        let mut ctx = chat_ctx("hi", false);
        assert_eq!(
            access(&down, &Req::get("/chat").method("POST"), &mut ctx),
            Outcome::Continue
        );
        assert_eq!(status(&ctx), "MISS");
    }

    #[test]
    fn keys_follow_the_scope_and_what_decides_the_answer() {
        let (_, port, seen) = server(|_| "$-1\r\n".into());
        let key_of = |conf: Value, text: &str, stream: bool| {
            let p = plugin(port, conf);
            let mut ctx = chat_ctx(text, stream);
            let mut req = Req::get("/chat").method("POST").header("x-team", "a:b");
            req.route_id = "r1".into();
            access(&p, &req, &mut ctx);
            ctx.ai.unwrap().cache.unwrap().key
        };
        let base = key_of(json!({}), "hi", false);
        assert!(base.starts_with("ai-cache:l1:route=r1:"), "{base}");
        assert_eq!(base, key_of(json!({}), "hi", false));
        assert_ne!(base, key_of(json!({}), "hello", false));
        assert_ne!(base, key_of(json!({}), "hi", true));
        let shared = key_of(
            json!({"cache_key": {"share_across_routes": true}}),
            "hi",
            false,
        );
        assert!(shared.starts_with("ai-cache:l1:shared:"), "{shared}");
        let vars = key_of(
            json!({"cache_key": {"include_vars": ["http_x_team"], "include_consumer": true}}),
            "hi",
            false,
        );
        assert!(
            vars.starts_with("ai-cache:l1:route=r1:consumer=:http_x_team=a%3Ab:"),
            "{vars}"
        );
        drop(seen);
    }

    #[test]
    fn only_complete_streams_and_plain_answers_are_stored() {
        let mut ai = AiCtx {
            client_protocol: Some(Protocol::OpenaiChat),
            ..Default::default()
        };
        assert_eq!(capture_format(&ai, b"{}"), Some("json"));
        assert_eq!(capture_format(&ai, b"data: {}\n\n"), None);
        ai.stream = true;
        assert_eq!(
            capture_format(&ai, b"data: {}\n\ndata: [DONE]\n\n"),
            Some("sse")
        );
        assert_eq!(capture_format(&ai, b"data: {}\n\n"), None);
        assert_eq!(capture_format(&ai, b"data: {}\n\ndata: [DONE]"), None);
        ai.client_protocol = Some(Protocol::AnthropicMessages);
        assert_eq!(
            capture_format(
                &ai,
                b"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
            ),
            Some("sse")
        );
    }

    #[test]
    fn the_semantic_window_and_its_context() {
        let msgs = vec![
            json!({"role": "system", "content": "be brief"}),
            json!({"role": "user", "content": "first"}),
            json!({"role": "assistant", "content": "ok"}),
            json!({"role": "user", "content": [{"type": "text", "text": "second"}]}),
        ];
        let m = MatchConf::default();
        assert_eq!(embed_text(&msgs, &m), "second");
        assert_eq!(context(&msgs, &m).len(), 3);
        let two = MatchConf {
            message_countback: Some(2),
            ..Default::default()
        };
        assert_eq!(embed_text(&msgs, &two), "first\nsecond");
        let all = MatchConf {
            message_countback: Some(9),
            ignore_system_prompts: Some(false),
            ..Default::default()
        };
        assert_eq!(embed_text(&msgs, &all), "be brief\nfirst\nsecond");
        assert!(has_nontext(
            &json!({"messages": [{"role": "user", "content": [{"type": "image_url"}]}]})
        ));
        assert!(has_nontext(
            &json!({"messages": [{"role": "assistant", "tool_calls": [{}]}]})
        ));
        assert!(!has_nontext(
            &json!({"messages": [{"role": "user", "content": "x"}]})
        ));
    }

    #[test]
    fn knn_replies_and_vectors() {
        let reply = Rv::Array(vec![
            Rv::Int(1),
            Rv::Bulk(b"doc".to_vec()),
            Rv::Array(
                [
                    "__score",
                    "0.02",
                    "response",
                    "{}",
                    "created_at",
                    "100",
                    "format",
                    "json",
                ]
                .iter()
                .map(|s| Rv::Bulk(s.as_bytes().to_vec()))
                .collect(),
            ),
        ]);
        let hit = parse_knn(&reply).unwrap();
        assert_eq!(
            (hit.body.as_str(), hit.created_at, hit.distance),
            ("{}", Some(100), 0.02)
        );
        assert_eq!(parse_knn(&Rv::Array(vec![Rv::Int(0)])), None);
        assert_eq!(pack_f32(&[1.0]), 1.0f32.to_le_bytes().to_vec());
    }

    #[test]
    fn configuration_is_checked() {
        let bad = |conf: Value| AiCache::from_conf(&conf).is_err();
        assert!(bad(json!({})));
        assert!(bad(json!({"redis_host": "r", "layers": ["semantic"]})));
        assert!(bad(
            json!({"redis_host": "r", "layers": ["exact", "semantic"]})
        ));
        assert!(bad(
            json!({"redis_host": "r", "layers": ["exact", "semantic"], "semantic": {
            "embedding": {"openai": {"api_key": "k"}}, "vector_search": {"redis": {}}}})
        ));
        assert!(!bad(
            json!({"redis_host": "r", "layers": ["exact", "semantic"], "semantic": {
            "embedding": {"openai": {"api_key": "k", "model": "m"}}, "vector_search": {"redis": {}}}})
        ));
    }
}
