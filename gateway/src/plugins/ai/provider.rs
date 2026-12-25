// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! LLM providers and the request sent to them, as APISIX 3.21's
//! ai-providers build it: the endpoint, the body (shaped by the instance's
//! `options` and `override`), the query and the headers.

use super::convert;
use super::{canonical, Protocol, Request};
use crate::plugins::{invalid, BuildError, PluginCtx, Reply, RequestInfo};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{json, Map, Value};
use std::collections::HashMap;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

/// A provider: where it listens and the protocols it speaks natively.
#[derive(Debug)]
pub struct Provider {
    pub name: &'static str,
    pub host: Option<&'static str>,
    /// Native protocols and their default paths.
    pub caps: &'static [(Protocol, &'static str)],
    /// Azure and Bedrock take the model from the URL.
    pub remove_model: bool,
    /// Bedrock: requests are signed with AWS Signature Version 4 and
    /// streams come as AWS event stream frames.
    pub aws: bool,
}

/// In the order APISIX lists them when refusing a protocol.
const OPENAI_CAPS: &[(Protocol, &str)] = &[
    (Protocol::OpenaiChat, "/v1/chat/completions"),
    (Protocol::OpenaiEmbeddings, "/v1/embeddings"),
    (Protocol::OpenaiResponses, "/v1/responses"),
];

pub const PROVIDERS: &[Provider] = &[
    Provider {
        name: "openai",
        host: Some("api.openai.com"),
        caps: OPENAI_CAPS,
        remove_model: false,
        aws: false,
    },
    Provider {
        name: "openai-compatible",
        host: None,
        caps: OPENAI_CAPS,
        remove_model: false,
        aws: false,
    },
    Provider {
        name: "deepseek",
        host: Some("api.deepseek.com"),
        caps: &[(Protocol::OpenaiChat, "/chat/completions")],
        remove_model: false,
        aws: false,
    },
    Provider {
        name: "openrouter",
        host: Some("openrouter.ai"),
        caps: &[(Protocol::OpenaiChat, "/api/v1/chat/completions")],
        remove_model: false,
        aws: false,
    },
    Provider {
        name: "aimlapi",
        host: Some("api.aimlapi.com"),
        caps: &[(Protocol::OpenaiChat, "/chat/completions")],
        remove_model: false,
        aws: false,
    },
    Provider {
        name: "azure-openai",
        host: None,
        caps: &[(Protocol::OpenaiChat, "/completions")],
        remove_model: true,
        aws: false,
    },
    Provider {
        name: "anthropic",
        host: Some("api.anthropic.com"),
        caps: &[
            (Protocol::OpenaiChat, "/v1/chat/completions"),
            (Protocol::AnthropicMessages, "/v1/messages"),
            (Protocol::AnthropicCountTokens, "/v1/messages/count_tokens"),
        ],
        remove_model: false,
        aws: false,
    },
    Provider {
        name: "gemini",
        host: Some("generativelanguage.googleapis.com"),
        caps: &[(Protocol::OpenaiChat, "/v1beta/openai/chat/completions")],
        remove_model: false,
        aws: false,
    },
    // the paths of Vertex AI and Bedrock depend on the instance and the model
    Provider {
        name: "vertex-ai",
        host: None,
        caps: &[(Protocol::OpenaiChat, ""), (Protocol::VertexPredict, "")],
        remove_model: false,
        aws: false,
    },
    Provider {
        name: "bedrock",
        host: None,
        caps: &[(Protocol::BedrockConverse, "")],
        remove_model: true,
        aws: true,
    },
];

/// A protocol converter: the client speaks one protocol, the provider
/// another.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Converter {
    /// Anthropic messages clients on an OpenAI chat provider.
    AnthropicToOpenai,
    /// OpenAI embeddings clients on Vertex AI's predict API.
    EmbeddingsToVertex,
}

impl Provider {
    pub fn find(name: &str) -> Option<&'static Provider> {
        PROVIDERS.iter().find(|p| p.name == name)
    }

    fn path(&self, protocol: Protocol) -> Option<&'static str> {
        self.caps
            .iter()
            .find(|(p, _)| *p == protocol)
            .map(|(_, path)| *path)
    }

    /// The host for `conf`, for providers whose host depends on it.
    pub fn target_host(&self, conf: &ProviderConf) -> Option<String> {
        let region = conf.region.as_deref()?;
        match self.name {
            "vertex-ai" => Some(format!("{region}-aiplatform.googleapis.com")),
            "bedrock" => Some(format!("bedrock-runtime.{region}.amazonaws.com")),
            _ => None,
        }
    }

    /// The path for `target`; `model` is the model sent (`""` when none).
    fn target_path(
        &self,
        target: Protocol,
        conf: &ProviderConf,
        model: &str,
        stream: bool,
    ) -> Option<String> {
        let project_region = conf.project_id.as_deref().zip(conf.region.as_deref());
        match (self.name, target) {
            ("vertex-ai", Protocol::OpenaiChat) => project_region.map(|(p, r)| {
                format!("/v1beta1/projects/{p}/locations/{r}/endpoints/openapi/chat/completions")
            }),
            ("vertex-ai", Protocol::VertexPredict) => project_region.map(|(p, r)| {
                format!(
                    "/v1/projects/{p}/locations/{r}/publishers/google/models/{}:predict",
                    escape(model)
                )
            }),
            ("bedrock", _) => (!model.is_empty()).then(|| {
                let suffix = if stream { "-stream" } else { "" };
                format!("/model/{}/converse{suffix}", escape(model))
            }),
            _ => self.path(target).map(str::to_string),
        }
    }

    /// The field `override.llm_options.max_tokens` sets, and whether it
    /// replaces `max_tokens` (OpenAI's newer name).
    fn max_tokens_field(&self, target: Protocol) -> Option<(&'static str, bool)> {
        match target {
            Protocol::OpenaiChat if self.name == "openai" => Some(("max_completion_tokens", true)),
            Protocol::OpenaiChat if matches!(self.name, "gemini" | "vertex-ai") => {
                Some(("max_completion_tokens", false))
            }
            Protocol::OpenaiChat | Protocol::AnthropicMessages => Some(("max_tokens", false)),
            Protocol::OpenaiResponses => Some(("max_output_tokens", false)),
            _ => None,
        }
    }
}

#[derive(Deserialize, JsonSchema)]
struct OverrideConf {
    endpoint: Option<String>,
    llm_options: Option<LlmOptions>,
    request_body: Option<Map<String, Value>>,
    #[serde(default)]
    request_body_force_override: bool,
}

#[derive(Deserialize, JsonSchema)]
#[serde(deny_unknown_fields)]
struct LlmOptions {
    max_tokens: Option<u64>,
}

/// What an instance is configured with (ai-proxy's top level, or one of
/// ai-proxy-multi's `instances`).
/// What `auth` takes: read by hand in [`Instance::from_conf`].
fn auth_schema(g: &mut schemars::SchemaGenerator) -> schemars::Schema {
    let strings = json!({"type": "object", "additionalProperties": {"type": "string"}});
    schemars::json_schema!({
        "type": "object",
        "properties": {
            "header": strings,
            "query": strings,
            "aws": g.subschema_for::<AwsAuth>(),
            "gcp": g.subschema_for::<GcpAuth>()
        },
        "additionalProperties": false
    })
}

#[derive(Deserialize, JsonSchema)]
pub struct InstanceConf {
    pub name: Option<String>,
    #[schemars(extend("enum" = [
        "openai", "openai-compatible", "deepseek", "openrouter", "aimlapi",
        "azure-openai", "anthropic", "gemini", "vertex-ai", "bedrock"
    ]))]
    pub provider: String,
    #[schemars(schema_with = "auth_schema")]
    pub auth: Option<Map<String, Value>>,
    pub options: Option<Map<String, Value>>,
    #[serde(rename = "override")]
    over: Option<OverrideConf>,
    pub weight: Option<i64>,
    #[serde(default)]
    pub priority: i64,
    pub checks: Option<Value>,
    pub provider_conf: Option<ProviderConf>,
}

/// `provider_conf`: where Vertex AI and Bedrock instances are.
#[derive(Debug, Clone, Default, Deserialize, JsonSchema)]
pub struct ProviderConf {
    pub project_id: Option<String>,
    pub region: Option<String>,
}

/// `auth.aws`: credentials to sign Bedrock requests with.
#[derive(Debug, Clone, Deserialize, JsonSchema)]
pub struct AwsAuth {
    pub access_key_id: String,
    pub secret_access_key: String,
    pub session_token: Option<String>,
}

/// `auth.gcp`: a service account whose tokens are sent to Vertex AI.
#[derive(Debug, Deserialize, JsonSchema)]
pub struct GcpAuth {
    pub service_account_json: Option<String>,
    pub max_ttl: Option<u64>,
    #[serde(default = "sixty")]
    pub expire_early_secs: u64,
    #[serde(skip)]
    cached: Mutex<Option<(String, Instant)>>,
}

fn sixty() -> u64 {
    60
}

impl GcpAuth {
    /// An access token, reused until its time is up
    /// (`ai-transport/auth.lua`).
    pub async fn token(&self) -> Result<String, String> {
        if let Some((t, until)) = self.cached.lock().unwrap().clone() {
            if Instant::now() < until {
                return Ok(t);
            }
        }
        let sa = self
            .service_account_json
            .clone()
            .or_else(|| std::env::var("GCP_SERVICE_ACCOUNT").ok())
            .filter(|s| !s.is_empty());
        let auth: Map<String, Value> = match sa {
            Some(sa) => serde_json::from_str(&sa)
                .map_err(|e| format!("invalid gcp service account json: {e}"))?,
            None => Map::new(),
        };
        let text = |k: &str| auth.get(k).and_then(Value::as_str).unwrap_or_default();
        let token_uri = auth
            .get("token_uri")
            .and_then(Value::as_str)
            .unwrap_or("https://oauth2.googleapis.com/token");
        let scope = match auth.get("scope") {
            Some(Value::String(s)) => s.clone(),
            Some(Value::Array(l)) => l
                .iter()
                .filter_map(Value::as_str)
                .collect::<Vec<_>>()
                .join(" "),
            _ => "https://www.googleapis.com/auth/cloud-platform".into(),
        };
        let t = crate::cloud::google_token(
            crate::cloud::http(),
            text("client_email"),
            text("private_key"),
            token_uri,
            &scope,
        )
        .await
        .map_err(|e| {
            log::error!("failed to refresh google oauth access token: {e}");
            "failed to get google oauth token".to_string()
        })?;
        let mut ttl = if t.expires_in > 0 {
            t.expires_in as u64
        } else {
            3600
        };
        if ttl > self.expire_early_secs {
            ttl -= self.expire_early_secs;
        }
        if let Some(max) = self.max_ttl {
            ttl = ttl.min(max);
        }
        *self.cached.lock().unwrap() =
            Some((t.token.clone(), Instant::now() + Duration::from_secs(ttl)));
        Ok(t.token)
    }
}

/// An endpoint: `scheme://host[:port][/path][?query]`.
#[derive(Debug, Clone, PartialEq)]
pub struct Endpoint {
    pub scheme: String,
    pub host: String,
    pub port: u16,
    /// Set when the endpoint has a path, even `/`: it replaces the
    /// provider's.
    pub path: Option<String>,
    pub query: Vec<(String, Option<String>)>,
}

impl Endpoint {
    /// Parses an endpoint as ai-proxy-multi checks it
    /// (`^(https?)://([^:/]+):?(%d*)/?.*$`).
    pub fn parse(url: &str) -> Option<Endpoint> {
        let (scheme, rest) = url.split_once("://")?;
        if scheme != "http" && scheme != "https" {
            return None;
        }
        let (authority, tail) = match rest.find(['/', '?']) {
            Some(i) => rest.split_at(i),
            None => (rest, ""),
        };
        let (host, port) = match authority.split_once(':') {
            Some((h, "")) => (h, None),
            Some((h, p)) => (h, Some(p.parse::<u16>().ok()?)),
            None => (authority, None),
        };
        if host.is_empty() || host.contains('@') {
            return None;
        }
        let (path, query) = match tail.split_once('?') {
            Some((p, q)) => (p, Some(q)),
            None => (tail, None),
        };
        Some(Endpoint {
            scheme: scheme.to_string(),
            host: host.to_string(),
            port: port.unwrap_or(if scheme == "https" { 443 } else { 80 }),
            path: (!path.is_empty()).then(|| path.to_string()),
            query: query.map(decode_args).unwrap_or_default(),
        })
    }
}

/// A configured instance, ready to send requests.
#[derive(Debug)]
pub struct Instance {
    pub name: String,
    pub provider: &'static Provider,
    pub auth_header: Vec<(String, String)>,
    pub auth_query: Vec<(String, String)>,
    pub options: Map<String, Value>,
    pub endpoint: Option<Endpoint>,
    pub max_tokens: Option<u64>,
    pub request_body: Map<String, Value>,
    pub force: bool,
    pub weight: u64,
    pub priority: i64,
    pub provider_conf: ProviderConf,
    pub aws: Option<AwsAuth>,
    pub gcp: Option<GcpAuth>,
    /// Health checks of ai-proxy-multi instances.
    pub health: Option<InstanceHealth>,
}

/// An instance's checker and the target it probes.
#[derive(Debug, Clone)]
pub struct InstanceHealth {
    pub checker: Arc<crate::health::Checker>,
    pub host: String,
    pub port: u16,
}

fn string_map(plugin: &str, what: &str, v: &Value) -> Result<Vec<(String, String)>, BuildError> {
    let Some(o) = v.as_object() else {
        return Err(invalid(plugin, format!("auth.{what} must be an object")));
    };
    o.iter()
        .map(|(k, v)| match v.as_str() {
            Some(s) => Ok((k.clone(), s.to_string())),
            None => Err(invalid(plugin, format!("auth.{what}.{k} must be a string"))),
        })
        .collect()
}

impl Instance {
    /// Where the instance's requests go: the endpoint, else the provider's
    /// host on 443 (APISIX's `resolve_endpoint`).
    pub fn node(&self) -> (String, u16) {
        if let Some(e) = &self.endpoint {
            return (e.host.clone(), e.port);
        }
        let host = self
            .provider
            .target_host(&self.provider_conf)
            .or_else(|| self.provider.host.map(str::to_string))
            .unwrap_or_else(|| match self.provider.name {
                "vertex-ai" => "aiplatform.googleapis.com".into(),
                _ => String::new(),
            });
        (host, 443)
    }

    /// A checker for `checks`, its probes carrying the instance's `auth`
    /// headers and query, as APISIX's `construct_upstream` does.
    pub fn checker(&self, owner: &str, checks: &Value) -> Result<InstanceHealth, String> {
        let mut checks = checks.clone();
        if let Some(active) = checks.get_mut("active").and_then(Value::as_object_mut) {
            if !self.auth_header.is_empty() {
                let list = active
                    .entry("req_headers")
                    .or_insert_with(|| Value::Array(Vec::new()));
                if let Some(list) = list.as_array_mut() {
                    for (k, v) in &self.auth_header {
                        let line = format!("{k}: {v}");
                        if !list.iter().any(|x| x.as_str() == Some(&line)) {
                            list.push(Value::String(line));
                        }
                    }
                }
            }
            if !self.auth_query.is_empty() {
                let path = active
                    .get("http_path")
                    .and_then(Value::as_str)
                    .unwrap_or("/")
                    .to_string();
                let sep = if path.contains('?') { '&' } else { '?' };
                let args: Vec<String> = self
                    .auth_query
                    .iter()
                    .map(|(k, v)| format!("{}={}", escape(k), escape(v)))
                    .collect();
                active.insert(
                    "http_path".into(),
                    Value::String(format!("{path}{sep}{}", args.join("&"))),
                );
            }
        }
        let parsed = crate::health::Checks::parse(&checks)?;
        let (host, node_port) = self.node();
        let port = parsed.active.port.unwrap_or(node_port);
        let spec = crate::health::TargetSpec {
            host: host.clone(),
            port,
            host_header: host
                .parse::<std::net::IpAddr>()
                .is_err()
                .then(|| host.clone()),
        };
        let checker = crate::health::checker(owner, &checks, vec![spec])?;
        Ok(InstanceHealth {
            checker,
            host,
            port,
        })
    }

    /// Whether the instance takes traffic by its health checks.
    pub fn healthy(&self) -> bool {
        self.health
            .as_ref()
            .is_none_or(|h| h.checker.healthy(&h.host, h.port))
    }

    pub fn from_conf(plugin: &str, c: InstanceConf, name: String) -> Result<Instance, BuildError> {
        let provider = Provider::find(&c.provider).ok_or_else(|| {
            invalid(
                plugin,
                format!("ai provider: {} is not supported.", c.provider),
            )
        })?;
        let mut auth_header = Vec::new();
        let mut auth_query = Vec::new();
        let mut aws = None;
        let mut gcp = None;
        for (k, v) in c.auth.iter().flatten() {
            if !["header", "query", "gcp", "aws"]
                .iter()
                .any(|p| k.contains(p))
            {
                return Err(invalid(
                    plugin,
                    format!("auth: additional property {k} is not allowed"),
                ));
            }
            match k.as_str() {
                "header" => auth_header = string_map(plugin, "header", v)?,
                "query" => auth_query = string_map(plugin, "query", v)?,
                "aws" => {
                    let a: AwsAuth = serde_json::from_value(v.clone())
                        .map_err(|e| invalid(plugin, format!("auth.aws: {e}")))?;
                    if a.access_key_id.is_empty()
                        || a.secret_access_key.is_empty()
                        || a.session_token.as_deref() == Some("")
                    {
                        return Err(invalid(plugin, "auth.aws: values must not be empty"));
                    }
                    aws = Some(a);
                }
                "gcp" => {
                    let g: GcpAuth = serde_json::from_value(v.clone())
                        .map_err(|e| invalid(plugin, format!("auth.gcp: {e}")))?;
                    if g.max_ttl == Some(0) {
                        return Err(invalid(plugin, "auth.gcp.max_ttl must be >= 1"));
                    }
                    gcp = Some(g);
                }
                _ => {}
            }
        }
        let over = c.over;
        let endpoint = match over.as_ref().and_then(|o| o.endpoint.as_deref()) {
            Some(e) => Some(Endpoint::parse(e).ok_or_else(|| invalid(plugin, "invalid endpoint"))?),
            None => None,
        };
        if let Some(rb) = over.as_ref().and_then(|o| o.request_body.as_ref()) {
            for (k, v) in rb {
                if Protocol::from_name(k).is_none() {
                    return Err(invalid(
                        plugin,
                        format!("override.request_body: additional property {k} is not allowed"),
                    ));
                }
                if !v.is_object() {
                    return Err(invalid(
                        plugin,
                        format!("override.request_body.{k} must be an object"),
                    ));
                }
            }
        }
        if over
            .as_ref()
            .and_then(|o| o.llm_options.as_ref())
            .and_then(|l| l.max_tokens)
            == Some(0)
        {
            return Err(invalid(
                plugin,
                "override.llm_options.max_tokens must be >= 1",
            ));
        }
        let provider_conf = c.provider_conf.unwrap_or_default();
        if provider_conf.region.as_deref() == Some("") {
            return Err(invalid(plugin, "provider_conf.region must not be empty"));
        }
        match provider.name {
            "vertex-ai"
                if (provider_conf.project_id.is_none() || provider_conf.region.is_none())
                    && endpoint.is_none() =>
            {
                return Err(invalid(
                    plugin,
                    "vertex-ai requires either provider_conf (project_id + region) or override.endpoint",
                ))
            }
            "bedrock" if provider_conf.region.is_none() => {
                return Err(invalid(plugin, "bedrock requires provider_conf.region"))
            }
            "bedrock" if aws.is_none() => {
                return Err(invalid(plugin, "bedrock requires auth.aws"))
            }
            _ => {}
        }
        let weight = c.weight.unwrap_or(0);
        if weight < 0 {
            return Err(invalid(plugin, "weight must be >= 0"));
        }
        Ok(Instance {
            name,
            provider,
            auth_header,
            auth_query,
            options: c.options.unwrap_or_default(),
            endpoint,
            max_tokens: over
                .as_ref()
                .and_then(|o| o.llm_options.as_ref())
                .and_then(|l| l.max_tokens),
            request_body: over
                .as_ref()
                .and_then(|o| o.request_body.clone())
                .unwrap_or_default(),
            force: over.as_ref().is_some_and(|o| o.request_body_force_override),
            weight: weight as u64,
            priority: c.priority,
            provider_conf,
            aws,
            gcp,
            health: None,
        })
    }

    /// The model sent upstream: the configured one, else the client's.
    pub fn model(&self, body: &Value) -> Option<String> {
        self.options
            .get("model")
            .or_else(|| body.get("model"))
            .and_then(|m| match m {
                Value::String(s) => Some(s.clone()),
                Value::Number(n) => Some(n.to_string()),
                _ => None,
            })
    }
}

/// A request ready to send to a provider.
#[derive(Debug, Clone, PartialEq)]
pub struct Outgoing {
    pub method: String,
    pub url: String,
    pub host: String,
    pub headers: Vec<(String, String)>,
    pub body: bytes::Bytes,
    /// The protocol the provider is sent.
    pub target: Protocol,
    pub converter: Option<Converter>,
    /// Tool names the converter changed (sent name -> client's name).
    pub renamed: HashMap<String, String>,
}

/// `ngx.decode_args`: `+` is a space, `%XX` decoded, a key without `=` is
/// a bare flag.
pub fn decode_args(q: &str) -> Vec<(String, Option<String>)> {
    q.split('&')
        .filter(|p| !p.is_empty())
        .map(|p| match p.split_once('=') {
            Some((k, v)) => (unescape(k), Some(unescape(v))),
            None => (unescape(p), None),
        })
        .collect()
}

fn unescape(s: &str) -> String {
    let b = s.as_bytes();
    let mut out = Vec::with_capacity(b.len());
    let mut i = 0;
    while i < b.len() {
        match b[i] {
            b'+' => out.push(b' '),
            b'%' if i + 2 < b.len() => {
                let hex = |c: u8| (c as char).to_digit(16);
                match (hex(b[i + 1]), hex(b[i + 2])) {
                    (Some(h), Some(l)) => {
                        out.push((h * 16 + l) as u8);
                        i += 2;
                    }
                    _ => out.push(b'%'),
                }
            }
            c => out.push(c),
        }
        i += 1;
    }
    String::from_utf8_lossy(&out).into_owned()
}

/// `ngx.escape_uri` for a query component.
pub fn escape(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for b in s.bytes() {
        if b.is_ascii_alphanumeric() || b"-._~".contains(&b) {
            out.push(b as char);
        } else {
            out.push_str(&format!("%{b:02X}"));
        }
    }
    out
}

fn encode_args(args: &[(String, Option<String>)]) -> String {
    args.iter()
        .map(|(k, v)| match v {
            Some(v) => format!("{}={}", escape(k), escape(v)),
            None => escape(k),
        })
        .collect::<Vec<_>>()
        .join("&")
}

/// Sets every value of `key` (in place when present).
fn upsert(args: &mut Vec<(String, Option<String>)>, key: &str, values: Vec<Option<String>>) {
    match args.iter().position(|(k, _)| k == key) {
        Some(at) => {
            args.retain(|(k, _)| k != key);
            let at = at.min(args.len());
            for (i, v) in values.into_iter().enumerate() {
                args.insert(at + i, (key.to_string(), v));
            }
        }
        None => args.extend(values.into_iter().map(|v| (key.to_string(), v))),
    }
}

/// Merges `patch` into `target` as APISIX's `merge.lua`: objects merge
/// recursively; anything else replaces only when forced or absent.
fn deep_merge(target: &mut Map<String, Value>, patch: &Map<String, Value>, force: bool) {
    for (k, pv) in patch {
        match (target.get_mut(k), pv) {
            (Some(Value::Object(t)), Value::Object(p)) => deep_merge(t, p, force),
            (Some(_), _) if !force => {}
            _ => {
                target.insert(k.clone(), pv.clone());
            }
        }
    }
}

/// Lua truthiness of a decoded JSON value (cjson's null is truthy).
fn truthy(v: Option<&Value>) -> bool {
    !matches!(v, None | Some(Value::Bool(false)))
}

/// The protocol the provider is sent: the client's when native, else the
/// target of a converter.
pub fn target(
    provider: &Provider,
    client: Protocol,
) -> Result<(Protocol, Option<Converter>), Reply> {
    if client == Protocol::Passthrough || provider.path(client).is_some() {
        return Ok((client, None));
    }
    let converted = match client {
        Protocol::AnthropicMessages if provider.path(Protocol::OpenaiChat).is_some() => {
            Some((Protocol::OpenaiChat, Converter::AnthropicToOpenai))
        }
        Protocol::OpenaiEmbeddings if provider.path(Protocol::VertexPredict).is_some() => {
            Some((Protocol::VertexPredict, Converter::EmbeddingsToVertex))
        }
        _ => None,
    };
    if let Some((t, c)) = converted {
        return Ok((t, Some(c)));
    }
    // token counting is this gateway's own: APISIX's list is kept
    let supported: Vec<&str> = provider
        .caps
        .iter()
        .filter(|(p, _)| *p != Protocol::AnthropicCountTokens)
        .map(|(p, _)| p.name())
        .collect();
    Err(super::text_reply(
        400,
        &format!(
            "provider {} does not support {} protocol (supported: {})",
            provider.name,
            client.name(),
            supported.join(", ")
        ),
    ))
}

/// The body sent upstream: the client's bytes (`raw`) when nothing
/// changes them, else the shaped body as canonical JSON.
pub fn shape_body(
    inst: &Instance,
    target: Protocol,
    mut body: Value,
    raw: Option<&bytes::Bytes>,
) -> bytes::Bytes {
    let mut changed = raw.is_none();
    if let Value::Object(b) = &mut body {
        match target {
            Protocol::OpenaiChat if truthy(b.get("stream")) => {
                b.insert("stream_options".into(), json!({"include_usage": true}));
                changed = true;
            }
            Protocol::BedrockConverse if b.remove("stream").is_some() => changed = true,
            _ => {}
        }
        for (k, v) in &inst.options {
            b.insert(k.clone(), v.clone());
            changed = true;
        }
        if let Some(n) = inst.max_tokens {
            if inst.provider.name == "bedrock" {
                let config = b
                    .entry("inferenceConfig")
                    .or_insert_with(|| Value::Object(Map::new()));
                if let Value::Object(c) = config {
                    c.insert("maxTokens".into(), n.into());
                }
                changed = true;
            } else if let Some((field, replaces)) = inst.provider.max_tokens_field(target) {
                b.insert(field.into(), n.into());
                if replaces {
                    b.remove("max_tokens");
                }
                changed = true;
            }
        }
        if let Some(Value::Object(patch)) = inst.request_body.get(target.name()) {
            deep_merge(b, patch, inst.force);
            changed = true;
        }
        if inst.provider.remove_model && b.remove("model").is_some() {
            changed = true;
        }
    }
    match raw {
        Some(raw) if !changed => raw.clone(),
        _ => canonical(&body).into(),
    }
}

/// The request a plugin makes to `inst` on its own (ai-request-rewrite's):
/// `body` in `target`, with the instance's auth and options, and none of
/// the client's headers or query.
pub fn sidecar(inst: &Instance, target: Protocol, body: Value) -> Result<Outgoing, Reply> {
    let body = shape_body(inst, target, body, None);
    let ep = inst.endpoint.as_ref();
    let scheme = ep.map_or("https", |e| e.scheme.as_str());
    let Some(host) = ep
        .map(|e| e.host.clone())
        .or(inst.provider.host.map(str::to_string))
    else {
        log::error!(
            "{}: no endpoint host for provider {}",
            inst.name,
            inst.provider.name
        );
        return Err(Reply::status_page(500));
    };
    let port = ep.map_or(if scheme == "https" { 443 } else { 80 }, |e| e.port);
    let model = inst
        .options
        .get("model")
        .and_then(Value::as_str)
        .unwrap_or_default();
    let path = match ep.and_then(|e| e.path.as_deref()) {
        Some(p) => p.to_string(),
        None => inst
            .provider
            .target_path(target, &inst.provider_conf, model, false)
            .ok_or_else(|| Reply::error(400, NO_PATH))?,
    };
    let mut args: Vec<(String, Option<String>)> = inst
        .auth_query
        .iter()
        .map(|(k, v)| (k.clone(), Some(v.clone())))
        .collect();
    for (k, v) in ep.map(|e| e.query.clone()).unwrap_or_default() {
        upsert(&mut args, &k, vec![v]);
    }
    let mut headers: Vec<(String, String)> = Vec::new();
    for (k, v) in &inst.auth_header {
        let k = k.to_ascii_lowercase();
        if !matches!(
            k.as_str(),
            "host" | "content-length" | "accept-encoding" | "content-type"
        ) {
            headers.retain(|(h, _)| *h != k);
            headers.push((k, v.clone()));
        }
    }
    headers.push(("content-type".into(), "application/json".into()));
    let mut url = format!("{scheme}://{host}:{port}{path}");
    if !args.is_empty() {
        url.push(if path.contains('?') { '&' } else { '?' });
        url.push_str(&encode_args(&args));
    }
    Ok(Outgoing {
        method: "POST".into(),
        url,
        host,
        headers,
        body,
        target,
        converter: None,
        renamed: HashMap::new(),
    })
}

/// The protocol a plugin speaks to a provider on its own: OpenAI chat when
/// the provider has it, else its first native one.
pub fn sidecar_protocol(provider: &Provider) -> Option<Protocol> {
    if provider.path(Protocol::OpenaiChat).is_some() {
        return Some(Protocol::OpenaiChat);
    }
    provider
        .caps
        .iter()
        .map(|(p, _)| *p)
        .find(|p| *p != Protocol::AnthropicCountTokens)
}

const NO_PATH: &str = "could not resolve upstream path: ensure the route or request body specifies a model, or that override.endpoint includes a path";

/// Builds the request to `inst` for a client request in `request`;
/// `gcp_token` is the instance's Google access token, when it has one.
pub fn build(
    inst: &Instance,
    request: &Request,
    req: &RequestInfo,
    ctx: &PluginCtx,
    gcp_token: Option<&str>,
) -> Result<Outgoing, Reply> {
    let (target, converter) = target(inst.provider, request.protocol)?;
    let mut renamed = HashMap::new();
    let converted = match converter {
        None => None,
        Some(c) => {
            let r = match c {
                Converter::AnthropicToOpenai => {
                    convert::anthropic_request(&request.body).map(|(b, map)| {
                        renamed = map;
                        b
                    })
                }
                Converter::EmbeddingsToVertex => convert::vertex_request(&request.body),
            };
            match r {
                Ok(b) => Some(b),
                Err(convert::Error::Msg(m)) => return Err(Reply::error(400, &m)),
                Err(convert::Error::Crash) => return Err(Reply::status_page(500)),
            }
        }
    };
    let body = match converted {
        Some(b) => shape_body(inst, target, b, None),
        None => shape_body(inst, target, request.body.clone(), Some(&request.raw)),
    };
    let ep = inst.endpoint.as_ref();
    let scheme = ep.map_or("https", |e| e.scheme.as_str());
    let target_host = inst.provider.target_host(&inst.provider_conf);
    let Some(host) = ep
        .map(|e| e.host.clone())
        .or(target_host)
        .or(inst.provider.host.map(str::to_string))
    else {
        // APISIX fails to connect: "connect: host is required"
        log::error!(
            "{}: no endpoint host for provider {}",
            inst.name,
            inst.provider.name
        );
        return Err(Reply::status_page(500));
    };
    let port = ep.map_or(443, |e| e.port);
    let passthrough = target == Protocol::Passthrough;
    let model = inst.model(&request.body).unwrap_or_default();
    let stream = request.protocol.streams(&request.body);
    let path = match ep.and_then(|e| e.path.as_deref()) {
        Some(p) => p.to_string(),
        None if passthrough => req.path.to_string(),
        None => inst
            .provider
            .target_path(target, &inst.provider_conf, &model, stream)
            .ok_or_else(|| Reply::error(400, NO_PATH))?,
    };
    let mut args: Vec<(String, Option<String>)> = inst
        .auth_query
        .iter()
        .map(|(k, v)| (k.clone(), Some(v.clone())))
        .collect();
    for (k, v) in ep.map(|e| e.query.clone()).unwrap_or_default() {
        upsert(&mut args, &k, vec![v]);
    }
    if passthrough {
        let client = decode_args(req.query.unwrap_or(""));
        let mut keys: Vec<&str> = Vec::new();
        for (k, _) in &client {
            if !keys.contains(&k.as_str()) {
                keys.push(k);
            }
        }
        for k in keys {
            if inst.auth_query.iter().any(|(a, _)| a == k) {
                continue;
            }
            let values = client
                .iter()
                .filter(|(c, _)| c == k)
                .map(|(_, v)| v.clone())
                .collect();
            upsert(&mut args, k, values);
        }
    }
    let method = if passthrough {
        req.method.to_string()
    } else {
        "POST".to_string()
    };
    let mut headers = headers(inst, req, ctx);
    if let Some(token) = gcp_token {
        set_header(&mut headers, "authorization", format!("Bearer {token}"));
    }
    if converter == Some(Converter::AnthropicToOpenai) {
        convert::openai_headers(&mut headers);
    }
    let query = encode_args(&args);
    let path = match (inst.provider.aws, inst.aws.as_ref()) {
        (true, Some(aws)) => {
            // sent with each segment decoded then escaped once, signed
            // escaped twice
            let region = inst.provider_conf.region.as_deref().unwrap_or_default();
            let canonical = encode_segments(&path, 2);
            sign_aws(
                &mut headers,
                aws,
                region,
                &method,
                &host,
                &canonical,
                &args,
                &body,
            );
            encode_segments(&path, 1)
        }
        _ => path,
    };
    let mut url = format!("{scheme}://{host}:{port}{path}");
    if !args.is_empty() {
        url.push(if path.contains('?') { '&' } else { '?' });
        url.push_str(&query);
    }
    Ok(Outgoing {
        method,
        url,
        host,
        headers,
        body,
        target,
        converter,
        renamed,
    })
}

fn set_header(headers: &mut Vec<(String, String)>, name: &str, value: String) {
    headers.retain(|(k, _)| k != name);
    headers.push((name.to_string(), value));
}

/// Each `/`-separated segment of `path` decoded, then escaped `times`
/// times (`auth-aws.lua`'s `normalize_and_encode_path`).
fn encode_segments(path: &str, times: usize) -> String {
    path.split('/')
        .map(|seg| {
            if seg.is_empty() {
                return String::new();
            }
            let mut s = unescape_path(seg);
            for _ in 0..times {
                s = escape(&s);
            }
            s
        })
        .collect::<Vec<_>>()
        .join("/")
}

/// `ngx.unescape_uri`: `%XX` decoded (`+` stays a plus).
fn unescape_path(s: &str) -> String {
    unescape(&s.replace('+', "%2B"))
}

/// Signs the request with AWS Signature Version 4 as lua-resty-aws does:
/// `host`, `x-amz-date` and the session token are signed.
#[allow(clippy::too_many_arguments)]
fn sign_aws(
    headers: &mut Vec<(String, String)>,
    aws: &AwsAuth,
    region: &str,
    method: &str,
    host: &str,
    path: &str,
    args: &[(String, Option<String>)],
    body: &[u8],
) {
    let date = crate::cloud::amz_date(crate::cloud::now_secs());
    let mut signed: Vec<(&str, &str)> = vec![("host", host), ("x-amz-date", &date)];
    if let Some(t) = aws.session_token.as_deref() {
        signed.push(("x-amz-security-token", t));
    }
    let mut query: Vec<(String, String)> = args
        .iter()
        .map(|(k, v)| (aws_escape(k), aws_escape(v.as_deref().unwrap_or(""))))
        .collect();
    query.sort();
    let query = query
        .iter()
        .map(|(k, v)| format!("{k}={v}"))
        .collect::<Vec<_>>()
        .join("&");
    let auth = crate::cloud::sigv4(
        method,
        path,
        &query,
        &signed,
        body,
        (&aws.access_key_id, &aws.secret_access_key),
        (region, "bedrock"),
    );
    set_header(headers, "authorization", auth);
    set_header(headers, "x-amz-date", date.clone());
    if let Some(t) = aws.session_token.as_deref() {
        set_header(headers, "x-amz-security-token", t.to_string());
    }
    set_header(headers, "host", host.to_string());
}

/// AWS's URI encoding: everything but `A-Za-z0-9-_.~`.
fn aws_escape(s: &str) -> String {
    escape(s)
}

/// Headers that belong to one connection, never forwarded.
const HOP_BY_HOP: &[&str] = &[
    "connection",
    "keep-alive",
    "proxy-connection",
    "te",
    "trailer",
    "transfer-encoding",
    "upgrade",
];

/// The client's headers, with APISIX's `X-Forwarded-*`, the instance's
/// auth headers over them and `Content-Type: application/json`.
fn headers(inst: &Instance, req: &RequestInfo, ctx: &PluginCtx) -> Vec<(String, String)> {
    let host_header = req
        .header("host")
        .filter(|h| !h.is_empty())
        .unwrap_or(req.host);
    let port = host_header
        .rsplit_once(':')
        .and_then(|(_, p)| p.parse::<u16>().ok())
        .or_else(|| ctx.server_addr.map(|a| a.port()))
        .map(|p| p.to_string())
        .unwrap_or_default();
    let forwarded = [
        (
            "x-forwarded-proto",
            if req.https { "https" } else { "http" }.to_string(),
        ),
        ("x-forwarded-host", host_header.to_string()),
        ("x-forwarded-port", port),
    ];
    let config: Vec<(String, String)> = inst
        .auth_header
        .iter()
        .map(|(k, v)| (k.to_ascii_lowercase(), v.clone()))
        .collect();
    let dropped = |name: &str| {
        matches!(
            name,
            "host" | "content-length" | "accept-encoding" | "content-type" | "forwarded"
        ) || HOP_BY_HOP.contains(&name)
            || forwarded.iter().any(|(f, _)| *f == name)
            || config.iter().any(|(c, _)| c == name)
    };
    let mut out: Vec<(String, String)> = req
        .headers
        .iter()
        .filter(|(k, _)| !dropped(k.as_str()))
        .filter_map(|(k, v)| Some((k.as_str().to_string(), v.to_str().ok()?.to_string())))
        .collect();
    out.extend(forwarded.into_iter().map(|(k, v)| (k.to_string(), v)));
    out.extend(config.into_iter().filter(|(k, _)| !dropped_after_config(k)));
    out.push(("content-type".into(), "application/json".into()));
    out
}

/// What the instance's auth headers cannot set either.
fn dropped_after_config(name: &str) -> bool {
    matches!(
        name,
        "host" | "content-length" | "accept-encoding" | "content-type"
    ) || HOP_BY_HOP.contains(&name)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn inst(conf: Value) -> Instance {
        let c: InstanceConf = serde_json::from_value(conf).unwrap();
        let name = format!("ai-proxy-{}", c.provider);
        Instance::from_conf("ai-proxy", c, name).unwrap()
    }

    fn request(path: &str, body: &str) -> Request {
        let v: Value = serde_json::from_str(body).unwrap();
        Request {
            protocol: super::super::detect(path, &v).unwrap(),
            body: v,
            raw: bytes::Bytes::copy_from_slice(body.as_bytes()),
        }
    }

    fn out(i: &Instance, r: &Request, req: &Req) -> Outgoing {
        build(i, r, &req.info(), &PluginCtx::default(), None).unwrap()
    }

    #[test]
    fn unchanged_bodies_go_out_as_sent() {
        let i =
            inst(json!({"provider": "openai", "auth": {"header": {"Authorization": "Bearer k"}}}));
        let body = r#"{"model": "gpt", "messages": [{"role":"user","content":"hi"}]}"#;
        let o = out(&i, &request("/chat", body), &Req::get("/chat?x=1"));
        assert_eq!(o.body, body.as_bytes());
        assert_eq!(o.url, "https://api.openai.com:443/v1/chat/completions");
        assert_eq!(o.method, "POST");
    }

    #[test]
    fn streams_ask_for_usage_and_options_overwrite() {
        let i = inst(json!({"provider": "openai-compatible",
            "override": {"endpoint": "http://llm:8080/v1/chat/completions?api-version=1"},
            "options": {"model": "m2", "temperature": 0.5}}));
        let body = r#"{"model":"m","stream":true,"stream_options":{"foo":1},"messages":[{"content":"hi","role":"user"}]}"#;
        let o = out(&i, &request("/chat", body), &Req::get("/chat"));
        assert_eq!(
            std::str::from_utf8(&o.body).unwrap(),
            r#"{"messages":[{"content":"hi","role":"user"}],"model":"m2","stream":true,"stream_options":{"include_usage":true},"temperature":0.5}"#
        );
        assert_eq!(o.url, "http://llm:8080/v1/chat/completions?api-version=1");
        assert_eq!(i.model(&request("/c", body).body).as_deref(), Some("m2"));
    }

    #[test]
    fn max_tokens_and_request_body_overrides() {
        let body = r#"{"model":"m","max_tokens":9,"messages":[],"meta":{"a":1,"keep":[1]}}"#;
        let openai = inst(json!({"provider": "openai",
            "override": {"llm_options": {"max_tokens": 50},
                         "request_body": {"openai-chat": {"meta": {"b": 2, "keep": [2]}, "new": [1]}}}}));
        let o = out(&openai, &request("/c", body), &Req::get("/c"));
        assert_eq!(
            std::str::from_utf8(&o.body).unwrap(),
            r#"{"max_completion_tokens":50,"messages":[],"meta":{"a":1,"b":2,"keep":[1]},"model":"m","new":[1]}"#
        );
        let forced = inst(json!({"provider": "deepseek",
            "override": {"llm_options": {"max_tokens": 50}, "request_body_force_override": true,
                         "request_body": {"openai-chat": {"meta": {"keep": [2]}}}}}));
        let o = out(&forced, &request("/c", body), &Req::get("/c"));
        assert_eq!(
            std::str::from_utf8(&o.body).unwrap(),
            r#"{"max_tokens":50,"messages":[],"meta":{"a":1,"keep":[2]},"model":"m"}"#
        );
        assert_eq!(o.url, "https://api.deepseek.com:443/chat/completions");
    }

    #[test]
    fn azure_drops_the_model() {
        let i = inst(
            json!({"provider": "azure-openai", "auth": {"header": {"api-key": "k"}},
            "override": {"endpoint": "https://r.openai.azure.com/openai/deployments/d/chat/completions?api-version=2024"}}),
        );
        let o = out(
            &i,
            &request("/c", r#"{"model":"m","messages":[]}"#),
            &Req::get("/c"),
        );
        assert_eq!(std::str::from_utf8(&o.body).unwrap(), r#"{"messages":[]}"#);
        assert!(o.headers.contains(&("api-key".into(), "k".into())));
        let no_host = inst(json!({"provider": "azure-openai"}));
        let err = build(
            &no_host,
            &request("/c", r#"{"messages":[]}"#),
            &Req::get("/c").info(),
            &PluginCtx::default(),
            None,
        );
        assert_eq!(err.unwrap_err().status, 500);
    }

    #[test]
    fn query_from_auth_endpoint_and_passthrough_client() {
        let i = inst(
            json!({"provider": "openai-compatible", "auth": {"query": {"key": "q"}},
            "override": {"endpoint": "http://llm/?ep=1"}}),
        );
        let chat = out(
            &i,
            &request("/c", r#"{"messages":[]}"#),
            &Req::get("/c?foo=bar"),
        );
        assert_eq!(chat.url, "http://llm:80/?key=q&ep=1");
        let mut put = Req::get("/pt/x?foo=bar&key=evil&flag");
        put.method = "PUT".into();
        let pt = out(&i, &request("/pt/x", r#"{"a":1}"#), &put);
        assert_eq!(pt.url, "http://llm:80/?key=q&ep=1&foo=bar&flag");
        assert_eq!(pt.method, "PUT");
        let bare =
            inst(json!({"provider": "openai-compatible", "override": {"endpoint": "http://llm"}}));
        let pt = out(
            &bare,
            &request("/pt/x", r#"{"a":1}"#),
            &Req::get("/pt/x?a=%2F+b"),
        );
        assert_eq!(pt.url, "http://llm:80/pt/x?a=%2F%20b");
    }

    #[test]
    fn headers_forward_the_client_under_the_config() {
        let i = inst(
            json!({"provider": "openai", "auth": {"header": {"Authorization": "Bearer cfg"}}}),
        );
        let req = Req::get("/c")
            .header("authorization", "Bearer client")
            .header("cookie", "a=b")
            .header("x-custom", "1")
            .header("accept-encoding", "gzip")
            .header("content-type", "application/json; charset=utf-8")
            .header("host", "gw.test:9080");
        let o = out(&i, &request("/c", r#"{"messages":[]}"#), &req);
        let h = |n: &str| {
            o.headers
                .iter()
                .filter(|(k, _)| k == n)
                .map(|(_, v)| v.as_str())
                .collect::<Vec<_>>()
        };
        assert_eq!(h("authorization"), ["Bearer cfg"]);
        assert_eq!(h("cookie"), ["a=b"]);
        assert_eq!(h("x-custom"), ["1"]);
        assert_eq!(h("content-type"), ["application/json"]);
        assert_eq!(h("x-forwarded-host"), ["gw.test:9080"]);
        assert_eq!(h("x-forwarded-port"), ["9080"]);
        assert_eq!(h("x-forwarded-proto"), ["http"]);
        assert!(h("accept-encoding").is_empty() && h("host").is_empty());
    }

    #[test]
    fn unsupported_protocols_and_providers() {
        let i = inst(json!({"provider": "deepseek"}));
        let err = build(
            &i,
            &request("/v1/embeddings", r#"{"input":"x"}"#),
            &Req::get("/v1/embeddings").info(),
            &PluginCtx::default(),
            None,
        )
        .unwrap_err();
        assert_eq!(err.status, 400);
        assert_eq!(err.body, "provider deepseek does not support openai-embeddings protocol (supported: openai-chat)");
        let conf_err = |c: Value| {
            let c: InstanceConf = serde_json::from_value(c).unwrap();
            match Instance::from_conf("ai-proxy", c, "x".into()) {
                Err(BuildError::Invalid(m)) => m,
                _ => panic!("accepted"),
            }
        };
        assert!(conf_err(json!({"provider": "bedrock"}))
            .contains("bedrock requires provider_conf.region"));
        assert!(
            conf_err(json!({"provider": "bedrock", "provider_conf": {"region": "us-east-1"}}))
                .contains("bedrock requires auth.aws")
        );
        assert!(conf_err(json!({"provider": "vertex-ai", "provider_conf": {"region": "r"}}))
            .contains("vertex-ai requires either provider_conf (project_id + region) or override.endpoint"));
        assert!(conf_err(
            json!({"provider": "bedrock", "provider_conf": {"region": "r"},
            "auth": {"aws": {"access_key_id": "a"}}})
        )
        .contains("auth.aws"));
        let c: InstanceConf =
            serde_json::from_value(json!({"provider": "openai", "auth": {"token": {}}})).unwrap();
        assert!(Instance::from_conf("ai-proxy", c, "x".into()).is_err());
        assert_eq!(Endpoint::parse("ftp://x"), None);
        assert_eq!(Endpoint::parse("https://h").unwrap().path, None);
        assert_eq!(
            Endpoint::parse("https://h/").unwrap().path.as_deref(),
            Some("/")
        );
    }

    #[test]
    fn anthropic_token_counting() {
        let a = inst(json!({"provider": "anthropic", "auth": {"header": {"x-api-key": "k"}}}));
        let r = request(
            "/v1/messages/count_tokens",
            r#"{"model":"claude","messages":[]}"#,
        );
        let o = out(&a, &r, &Req::get("/v1/messages/count_tokens"));
        assert_eq!(
            o.url,
            "https://api.anthropic.com:443/v1/messages/count_tokens"
        );
        let err = build(
            &inst(json!({"provider": "openai"})),
            &r,
            &Req::get("/v1/messages/count_tokens").info(),
            &PluginCtx::default(),
            None,
        )
        .unwrap_err();
        assert_eq!(err.status, 400);
    }

    #[test]
    fn gemini_and_vertex_chat() {
        let g = inst(
            json!({"provider": "gemini", "auth": {"header": {"Authorization": "Bearer k"}},
            "override": {"llm_options": {"max_tokens": 9}}}),
        );
        let o = out(
            &g,
            &request("/c", r#"{"messages":[],"max_tokens":3}"#),
            &Req::get("/c"),
        );
        assert_eq!(
            o.url,
            "https://generativelanguage.googleapis.com:443/v1beta/openai/chat/completions"
        );
        let body: Value = serde_json::from_slice(&o.body).unwrap();
        assert_eq!(
            body,
            json!({"messages": [], "max_tokens": 3, "max_completion_tokens": 9})
        );

        let v = inst(json!({"provider": "vertex-ai", "auth": {"gcp": {}},
            "provider_conf": {"project_id": "p1", "region": "us-central1"}}));
        let r = request("/c", r#"{"model":"google/gemini-2.0-flash","messages":[]}"#);
        let o = build(
            &v,
            &r,
            &Req::get("/c").info(),
            &PluginCtx::default(),
            Some("tok"),
        )
        .unwrap();
        assert_eq!(
            o.url,
            "https://us-central1-aiplatform.googleapis.com:443/v1beta1/projects/p1/locations/us-central1/endpoints/openapi/chat/completions"
        );
        assert!(o
            .headers
            .contains(&("authorization".into(), "Bearer tok".into())));
        // an endpoint without a path leaves no path to send to
        let v = inst(json!({"provider": "vertex-ai", "auth": {"gcp": {}},
            "override": {"endpoint": "https://vertex.example"}}));
        let err = build(
            &v,
            &r,
            &Req::get("/c").info(),
            &PluginCtx::default(),
            Some("t"),
        )
        .unwrap_err();
        assert_eq!(
            (err.status, err.body.as_str()),
            (400, format!("{}\n", json!({"error_msg": NO_PATH})).as_str())
        );
    }

    #[test]
    fn embeddings_convert_for_vertex_predict() {
        let v = inst(json!({"provider": "vertex-ai", "auth": {"gcp": {}},
            "provider_conf": {"project_id": "p1", "region": "eu"}}));
        let r = request(
            "/v1/embeddings",
            r#"{"model":"text-embedding-005","input":["a","b"]}"#,
        );
        let o = build(
            &v,
            &r,
            &Req::get("/v1/embeddings").info(),
            &PluginCtx::default(),
            Some("t"),
        )
        .unwrap();
        assert_eq!(o.target, Protocol::VertexPredict);
        assert_eq!(o.converter, Some(Converter::EmbeddingsToVertex));
        assert_eq!(
            o.url,
            "https://eu-aiplatform.googleapis.com:443/v1/projects/p1/locations/eu/publishers/google/models/text-embedding-005:predict"
        );
        assert_eq!(
            &o.body[..],
            br#"{"instances":[{"content":"a"},{"content":"b"}]}"#
        );
        let err = build(
            &v,
            &request("/v1/embeddings", r#"{"input":[true]}"#),
            &Req::get("/v1/embeddings").info(),
            &PluginCtx::default(),
            Some("t"),
        )
        .unwrap_err();
        assert_eq!(err.status, 400);
        assert!(err.body.contains("unsupported input type at index 1"));
    }

    #[test]
    fn anthropic_clients_on_openai_providers() {
        let i = inst(
            json!({"provider": "openai", "auth": {"header": {"Authorization": "Bearer sk"}},
            "options": {"model": "gpt-4.1-mini"}}),
        );
        let r = request(
            "/v1/messages",
            r#"{"model":"claude","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"hi"}]}"#,
        );
        let req = Req::get("/v1/messages")
            .method("POST")
            .header("x-api-key", "client-key")
            .header("anthropic-version", "2023-06-01");
        let o = build(&i, &r, &req.info(), &PluginCtx::default(), None).unwrap();
        assert_eq!(o.url, "https://api.openai.com:443/v1/chat/completions");
        assert_eq!(o.converter, Some(Converter::AnthropicToOpenai));
        let body: Value = serde_json::from_slice(&o.body).unwrap();
        assert_eq!(
            body,
            json!({"model": "gpt-4.1-mini", "max_completion_tokens": 10, "stream": true,
                "stream_options": {"include_usage": true},
                "messages": [{"role": "user", "content": "hi"}]})
        );
        let names: Vec<&str> = o.headers.iter().map(|(k, _)| k.as_str()).collect();
        assert!(!names.contains(&"x-api-key") && !names.contains(&"anthropic-version"));
        assert!(o
            .headers
            .contains(&("authorization".into(), "Bearer sk".into())));
        let err = build(
            &i,
            &request("/v1/messages", r#"{"messages":[{"role":1}]}"#),
            &Req::get("/v1/messages").info(),
            &PluginCtx::default(),
            None,
        )
        .unwrap_err();
        assert_eq!(err.body, "{\"error_msg\":\"invalid message at index 1\"}\n");
    }

    #[test]
    fn bedrock_requests_are_signed() {
        let b = inst(json!({"provider": "bedrock",
            "auth": {"aws": {"access_key_id": "AKID", "secret_access_key": "secret", "session_token": "tok"}},
            "provider_conf": {"region": "us-east-1"},
            "options": {"model": "anthropic.claude-3-5-sonnet-20240620-v1:0"},
            "override": {"llm_options": {"max_tokens": 50}}}));
        let r = request(
            "/model/x/converse",
            r#"{"stream":true,"messages":[{"role":"user","content":[{"text":"hi"}]}]}"#,
        );
        let o = build(
            &b,
            &r,
            &Req::get("/model/x/converse").info(),
            &PluginCtx::default(),
            None,
        )
        .unwrap();
        assert_eq!(
            o.url,
            "https://bedrock-runtime.us-east-1.amazonaws.com:443/model/anthropic.claude-3-5-sonnet-20240620-v1%3A0/converse-stream"
        );
        let body: Value = serde_json::from_slice(&o.body).unwrap();
        assert_eq!(
            body,
            json!({"inferenceConfig": {"maxTokens": 50},
            "messages": [{"role": "user", "content": [{"text": "hi"}]}]})
        );
        let h = |n: &str| {
            o.headers
                .iter()
                .find(|(k, _)| k == n)
                .map(|(_, v)| v.clone())
        };
        assert_eq!(
            h("host").as_deref(),
            Some("bedrock-runtime.us-east-1.amazonaws.com")
        );
        assert_eq!(h("x-amz-security-token").as_deref(), Some("tok"));
        let date = h("x-amz-date").unwrap();
        let auth = h("authorization").unwrap();
        assert!(auth.starts_with(&format!(
            "AWS4-HMAC-SHA256 Credential=AKID/{}/us-east-1/bedrock/aws4_request, SignedHeaders=host;x-amz-date;x-amz-security-token, Signature=",
            &date[..8]
        )));
        // the signature covers the path escaped twice
        let expected = crate::cloud::sigv4(
            "POST",
            "/model/anthropic.claude-3-5-sonnet-20240620-v1%253A0/converse-stream",
            "",
            &[
                ("host", "bedrock-runtime.us-east-1.amazonaws.com"),
                ("x-amz-date", &date),
                ("x-amz-security-token", "tok"),
            ],
            &o.body,
            ("AKID", "secret"),
            ("us-east-1", "bedrock"),
        );
        assert_eq!(auth, expected);
        // no model: no path
        let b = inst(
            json!({"provider": "bedrock", "auth": {"aws": {"access_key_id": "a", "secret_access_key": "s"}},
            "provider_conf": {"region": "us-east-1"}}),
        );
        let err = build(
            &b,
            &request("/x/converse", r#"{"messages":[]}"#),
            &Req::get("/x/converse").info(),
            &PluginCtx::default(),
            None,
        )
        .unwrap_err();
        assert_eq!(err.status, 400);
    }
}
