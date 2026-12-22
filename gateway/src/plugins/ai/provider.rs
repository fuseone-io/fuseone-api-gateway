//! LLM providers and the request sent to them, as APISIX 3.21's
//! ai-providers build it: the endpoint, the body (shaped by the instance's
//! `options` and `override`), the query and the headers.

use super::{canonical, Protocol, Request};
use crate::plugins::{invalid, BuildError, PluginCtx, Reply, RequestInfo};
use serde::Deserialize;
use serde_json::{Map, Value};

/// A provider: where it listens and the protocols it speaks natively.
#[derive(Debug)]
pub struct Provider {
    pub name: &'static str,
    pub host: Option<&'static str>,
    /// Native protocols and their default paths.
    pub caps: &'static [(Protocol, &'static str)],
    /// Azure takes the model from the deployment in the URL.
    pub remove_model: bool,
}

const OPENAI_CAPS: &[(Protocol, &str)] = &[
    (Protocol::OpenaiChat, "/v1/chat/completions"),
    (Protocol::OpenaiResponses, "/v1/responses"),
    (Protocol::OpenaiEmbeddings, "/v1/embeddings"),
];

pub const PROVIDERS: &[Provider] = &[
    Provider {
        name: "openai",
        host: Some("api.openai.com"),
        caps: OPENAI_CAPS,
        remove_model: false,
    },
    Provider {
        name: "openai-compatible",
        host: None,
        caps: OPENAI_CAPS,
        remove_model: false,
    },
    Provider {
        name: "deepseek",
        host: Some("api.deepseek.com"),
        caps: &[(Protocol::OpenaiChat, "/chat/completions")],
        remove_model: false,
    },
    Provider {
        name: "openrouter",
        host: Some("openrouter.ai"),
        caps: &[(Protocol::OpenaiChat, "/api/v1/chat/completions")],
        remove_model: false,
    },
    Provider {
        name: "aimlapi",
        host: Some("api.aimlapi.com"),
        caps: &[(Protocol::OpenaiChat, "/chat/completions")],
        remove_model: false,
    },
    Provider {
        name: "azure-openai",
        host: None,
        caps: &[(Protocol::OpenaiChat, "/completions")],
        remove_model: true,
    },
    Provider {
        name: "anthropic",
        host: Some("api.anthropic.com"),
        caps: &[
            (Protocol::OpenaiChat, "/v1/chat/completions"),
            (Protocol::AnthropicMessages, "/v1/messages"),
        ],
        remove_model: false,
    },
];

/// Providers APISIX has that this gateway does not run yet.
const LATER: &[&str] = &["gemini", "vertex-ai", "bedrock"];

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

    /// The field `override.llm_options.max_tokens` sets, and whether it
    /// replaces `max_tokens` (OpenAI's newer name).
    fn max_tokens_field(&self, target: Protocol) -> Option<(&'static str, bool)> {
        match target {
            Protocol::OpenaiChat if self.name == "openai" => Some(("max_completion_tokens", true)),
            Protocol::OpenaiChat | Protocol::AnthropicMessages => Some(("max_tokens", false)),
            Protocol::OpenaiResponses => Some(("max_output_tokens", false)),
            _ => None,
        }
    }
}

#[derive(Deserialize)]
struct OverrideConf {
    endpoint: Option<String>,
    llm_options: Option<LlmOptions>,
    request_body: Option<Map<String, Value>>,
    #[serde(default)]
    request_body_force_override: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct LlmOptions {
    max_tokens: Option<u64>,
}

/// What an instance is configured with (ai-proxy's top level, or one of
/// ai-proxy-multi's `instances`).
#[derive(Deserialize)]
pub struct InstanceConf {
    pub name: Option<String>,
    pub provider: String,
    pub auth: Option<Map<String, Value>>,
    pub options: Option<Map<String, Value>>,
    #[serde(rename = "override")]
    over: Option<OverrideConf>,
    pub weight: Option<i64>,
    #[serde(default)]
    pub priority: i64,
    pub checks: Option<Value>,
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
    pub fn from_conf(plugin: &str, c: InstanceConf, name: String) -> Result<Instance, BuildError> {
        if LATER.contains(&c.provider.as_str()) {
            return Err(invalid(
                plugin,
                format!(
                    "provider {} is not supported by this gateway yet",
                    c.provider
                ),
            ));
        }
        let provider = Provider::find(&c.provider).ok_or_else(|| {
            invalid(
                plugin,
                format!("ai provider: {} is not supported.", c.provider),
            )
        })?;
        let mut auth_header = Vec::new();
        let mut auth_query = Vec::new();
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
fn escape(s: &str) -> String {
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

/// The protocol the provider is sent: the client's when native.
pub fn target(provider: &Provider, client: Protocol) -> Result<Protocol, Reply> {
    if client == Protocol::Passthrough || provider.path(client).is_some() {
        return Ok(client);
    }
    let supported: Vec<&str> = provider.caps.iter().map(|(p, _)| p.name()).collect();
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

/// The body sent upstream: the client's bytes when nothing changes them,
/// else the shaped body as canonical JSON.
pub fn shape_body(inst: &Instance, target: Protocol, request: &Request) -> bytes::Bytes {
    let mut body = request.body.clone();
    let mut changed = false;
    if let Value::Object(b) = &mut body {
        if target == Protocol::OpenaiChat && truthy(b.get("stream")) {
            b.insert(
                "stream_options".into(),
                serde_json::json!({"include_usage": true}),
            );
            changed = true;
        }
        for (k, v) in &inst.options {
            b.insert(k.clone(), v.clone());
            changed = true;
        }
        if let (Some(n), Some((field, replaces))) =
            (inst.max_tokens, inst.provider.max_tokens_field(target))
        {
            b.insert(field.into(), n.into());
            if replaces {
                b.remove("max_tokens");
            }
            changed = true;
        }
        if let Some(Value::Object(patch)) = inst.request_body.get(target.name()) {
            deep_merge(b, patch, inst.force);
            changed = true;
        }
        if inst.provider.remove_model && b.remove("model").is_some() {
            changed = true;
        }
    }
    if changed {
        canonical(&body).into()
    } else {
        request.raw.clone()
    }
}

/// Builds the request to `inst` for a client request in `request`.
pub fn build(
    inst: &Instance,
    request: &Request,
    req: &RequestInfo,
    ctx: &PluginCtx,
) -> Result<Outgoing, Reply> {
    let target = target(inst.provider, request.protocol)?;
    let body = shape_body(inst, target, request);
    let ep = inst.endpoint.as_ref();
    let scheme = ep.map_or("https", |e| e.scheme.as_str());
    let Some(host) = ep.map(|e| e.host.as_str()).or(inst.provider.host) else {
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
    let path = match ep.and_then(|e| e.path.as_deref()) {
        Some(p) => p.to_string(),
        None if passthrough => req.path.to_string(),
        None => inst.provider.path(target).unwrap_or("/").to_string(),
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
    let mut url = format!("{scheme}://{host}:{port}{path}");
    if !args.is_empty() {
        url.push(if path.contains('?') { '&' } else { '?' });
        url.push_str(&encode_args(&args));
    }
    Ok(Outgoing {
        method: if passthrough {
            req.method.to_string()
        } else {
            "POST".into()
        },
        url,
        host: host.to_string(),
        headers: headers(inst, req, ctx),
        body,
    })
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
        build(i, r, &req.info(), &PluginCtx::default()).unwrap()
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
            &request("/v1/messages", r#"{"messages":[]}"#),
            &Req::get("/v1/messages").info(),
            &PluginCtx::default(),
        )
        .unwrap_err();
        assert_eq!(err.status, 400);
        assert_eq!(err.body, "provider deepseek does not support anthropic-messages protocol (supported: openai-chat)");
        let c: InstanceConf = serde_json::from_value(json!({"provider": "bedrock"})).unwrap();
        assert!(Instance::from_conf("ai-proxy", c, "x".into()).is_err());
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
}
