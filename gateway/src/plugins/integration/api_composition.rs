// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `api-composition` (FuseOne's own, wave 2), ported from `custom-plugins/`:
//! answers the request itself from calls to other services (`steps`), run
//! one after the other or all at once, then shaped by `response_template`.
//!
//! As in the Lua plugin:
//! - `$ctx.<key>` in a step reads what earlier steps stored (a step's
//!   decoded answer under its `id`, `extract`ed values under their
//!   `target`); then `$name` reads the nginx variable. In parallel mode
//!   every step is prepared before any answer is in, so `$ctx` is empty.
//! - Any answer is a success, whatever its status; a failure is a network
//!   error or a refused URL. `on_error`: skip (the default), abort (502)
//!   or fallback (`fallback_value`).
//! - A URL whose host is a private IPv4 address is refused; host names are
//!   not resolved for that check, and TLS certificates are not verified.
//! - Without a template the answer is everything stored, as JSON.

use crate::lua::{cjson_decode, cjson_encode};
use crate::plugins::{
    invalid, parse, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use regex::Regex;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{Map, Value};
use std::sync::LazyLock;
use std::time::Duration;

const NAME: &str = "api-composition";

static CTX_VAR: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"(?-u)\$ctx\.([a-zA-Z_]\w*)").unwrap());
static NGX_VAR: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"(?-u)\$([a-zA-Z_]\w*)").unwrap());
static HOST: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"https?://([^/:]+)").unwrap());
static IPV4: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^([0-9]+)\.([0-9]+)\.([0-9]+)\.([0-9]+)$").unwrap());
/// lua-resty-http's URL pattern: what it does not match is a `bad uri`.
static RESTY_URI: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^(?:(https?):)?//((?:[^\[\]:/?]+)|(?:\[.+\]))(?::(\d+))?([^?]*)\??(.*)").unwrap()
});

/// What steps stored, by key.
type Data = Map<String, Value>;

fn three_seconds() -> i64 {
    3000
}

#[derive(Deserialize, JsonSchema)]
struct ExtractConf {
    source: String,
    target: String,
}

#[derive(Deserialize, JsonSchema)]
struct StepConf {
    id: String,
    uri: String,
    #[schemars(extend("enum" = ["GET", "POST", "PUT", "DELETE", "PATCH", "HEAD"], "default" = "GET"))]
    method: Option<String>,
    #[serde(default)]
    headers: Map<String, Value>,
    #[serde(default)]
    body: String,
    #[serde(default = "three_seconds")]
    #[schemars(range(min = 100, max = 60000))]
    timeout: i64,
    #[serde(default)]
    extract: Vec<ExtractConf>,
    #[schemars(extend("enum" = ["skip", "abort", "fallback"], "default" = "skip"))]
    on_error: Option<String>,
    #[serde(default)]
    fallback_value: String,
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    steps: Vec<StepConf>,
    #[schemars(extend("enum" = ["sequential", "parallel"], "default" = "sequential"))]
    execution: Option<String>,
    #[serde(default)]
    response_template: String,
    response_status: Option<i64>,
    response_content_type: Option<String>,
    /// Check the services' certificates (chain to a public root and name).
    /// On by default; turn off only for a service you trust on the path.
    #[serde(default = "verify_by_default")]
    ssl_verify: bool,
}

fn verify_by_default() -> bool {
    true
}

#[derive(Clone, Copy, PartialEq)]
enum OnError {
    Skip,
    Abort,
    Fallback,
}

struct Step {
    id: String,
    uri: String,
    method: reqwest::Method,
    headers: Vec<(String, String)>,
    body: String,
    extract: Vec<ExtractConf>,
    on_error: OnError,
    fallback: String,
    client: reqwest::Client,
}

pub struct ApiComposition {
    steps: Vec<Step>,
    parallel: bool,
    template: String,
    status: u16,
    content_type: String,
}

impl ApiComposition {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.steps.is_empty() {
            return Err(invalid(NAME, "steps must not be empty"));
        }
        let parallel = match c.execution.as_deref().unwrap_or("sequential") {
            "sequential" => false,
            "parallel" => true,
            other => {
                return Err(invalid(
                    NAME,
                    format!("execution {other:?} is not supported"),
                ))
            }
        };
        let status = c.response_status.unwrap_or(200);
        if !(100..=599).contains(&status) {
            return Err(invalid(NAME, "response_status must be between 100 and 599"));
        }
        let steps = c
            .steps
            .into_iter()
            .map(|step| Step::new(step, c.ssl_verify))
            .collect::<Result<_, _>>()?;
        Ok(ApiComposition {
            steps,
            parallel,
            template: c.response_template,
            status: status as u16,
            content_type: c
                .response_content_type
                .unwrap_or_else(|| "application/json".into()),
        })
    }

    async fn run(&self, req: &RequestInfo<'_>, ctx: &PluginCtx) -> Reply {
        let mut data = Data::new();
        if self.parallel {
            // every call is prepared, with nothing stored yet, then sent
            let calls: Vec<_> = self
                .steps
                .iter()
                .map(|step| match step.prepare(&data, req, ctx) {
                    Ok(call) => Ok(tokio::spawn(call)),
                    Err(e) => Err(e),
                })
                .collect();
            for (step, call) in self.steps.iter().zip(calls) {
                let result = match call {
                    Ok(task) => task.await.unwrap_or_else(|_| Err("thread failed".into())),
                    Err(e) => Err(e),
                };
                if let Some(abort) = step.store(result, &mut data) {
                    return abort;
                }
            }
        } else {
            for step in &self.steps {
                let result = match step.prepare(&data, req, ctx) {
                    Ok(call) => call.await,
                    Err(e) => Err(e),
                };
                if let Some(abort) = step.store(result, &mut data) {
                    return abort;
                }
            }
        }
        let body = if self.template.is_empty() {
            cjson_encode(&Value::Object(data))
        } else {
            let text = substitute(&self.template, &data, req, ctx);
            match cjson_decode(text.as_bytes()) {
                Some(doc) if doc != Value::Bool(false) => cjson_encode(&doc),
                _ => text,
            }
        };
        Reply {
            status: self.status,
            headers: vec![("content-type".into(), self.content_type.clone())],
            body: format!("{body}\n"),
        }
    }
}

/// A step's outcome: its decoded answer (none for an empty one) or why it
/// failed.
type StepResult = Result<Option<Value>, String>;

impl Step {
    fn new(c: StepConf, ssl_verify: bool) -> Result<Self, BuildError> {
        if c.id.is_empty() || c.uri.is_empty() {
            return Err(invalid(NAME, "a step's id and uri must not be empty"));
        }
        let method = match c.method.as_deref().unwrap_or("GET") {
            m @ ("GET" | "POST" | "PUT" | "DELETE" | "PATCH" | "HEAD") => {
                reqwest::Method::from_bytes(m.as_bytes()).expect("a valid method")
            }
            other => return Err(invalid(NAME, format!("method {other:?} is not supported"))),
        };
        if !(100..=60_000).contains(&c.timeout) {
            return Err(invalid(
                NAME,
                "a step's timeout must be between 100 and 60000",
            ));
        }
        let on_error = match c.on_error.as_deref().unwrap_or("skip") {
            "skip" => OnError::Skip,
            "abort" => OnError::Abort,
            "fallback" => OnError::Fallback,
            other => {
                return Err(invalid(
                    NAME,
                    format!("on_error {other:?} is not supported"),
                ))
            }
        };
        let mut headers = Vec::new();
        for (k, v) in c.headers {
            match v {
                Value::String(v) => headers.push((k, v)),
                _ => return Err(invalid(NAME, format!("header {k} must be a string"))),
            }
        }
        let t = Duration::from_millis(c.timeout as u64);
        let client = reqwest::Client::builder()
            .connect_timeout(t)
            .read_timeout(t)
            // lua-resty-http has the three timeouts: a bound on the whole call
            .timeout(t * 3)
            .redirect(reqwest::redirect::Policy::none())
            .no_proxy()
            .danger_accept_invalid_certs(!ssl_verify)
            .build()
            .map_err(|e| invalid(NAME, e))?;
        Ok(Step {
            id: c.id,
            uri: c.uri,
            method,
            headers,
            body: c.body,
            extract: c.extract,
            on_error,
            fallback: c.fallback_value,
            client,
        })
    }

    /// The call, ready to send, or why it cannot be made.
    fn prepare(
        &self,
        data: &Data,
        req: &RequestInfo,
        ctx: &PluginCtx,
    ) -> Result<impl std::future::Future<Output = StepResult> + Send + 'static, String> {
        let uri = substitute(&self.uri, data, req, ctx);
        if uri.is_empty() {
            return Err("empty URI".into());
        }
        let host = HOST.captures(&uri).map(|c| c[1].to_string());
        if let Some(o) = host.as_deref().and_then(|h| IPV4.captures(h)) {
            if super::http_callout::private_ipv4([&o[1], &o[2], &o[3], &o[4]]) {
                return Err("SSRF protection: private IP blocked".into());
            }
        }
        let bad = || format!("request failed: bad uri: {uri}");
        let parts = RESTY_URI.captures(&uri).ok_or_else(bad)?;
        let url = if parts.get(1).is_some() {
            uri.clone()
        } else {
            format!("http:{uri}")
        };
        let url = reqwest::Url::parse(&url).map_err(|_| bad())?;
        let mut call = self.client.request(self.method.clone(), url);
        let mut typed = false;
        for (k, v) in &self.headers {
            typed |= k.eq_ignore_ascii_case("content-type");
            let v = substitute(v, data, req, ctx);
            match (
                reqwest::header::HeaderName::from_bytes(k.as_bytes()),
                reqwest::header::HeaderValue::from_str(&v),
            ) {
                (Ok(name), Ok(value)) => {
                    let mut map = reqwest::header::HeaderMap::new();
                    map.insert(name, value);
                    call = call.headers(map);
                }
                _ => log::warn!("{NAME}: header {k} is not valid: not sent"),
            }
        }
        if !typed {
            call = call.header("Content-Type", "application/json");
        }
        if !self.body.is_empty() {
            call = call.body(substitute(&self.body, data, req, ctx));
        } else if matches!(self.method.as_str(), "POST" | "PUT" | "PATCH") {
            // lua-resty-http frames these with an empty body
            call = call.header("Content-Length", "0");
        }
        Ok(async move {
            let failed = |e: reqwest::Error| format!("request failed: {}", describe(&e));
            let res = call.send().await.map_err(failed)?;
            let body = res.bytes().await.map_err(failed)?;
            Ok(decode_answer(&body))
        })
    }

    /// Stores the outcome; the answer when the composition is aborted.
    fn store(&self, result: StepResult, data: &mut Data) -> Option<Reply> {
        match result {
            Ok(answer) => {
                let extracted: Vec<_> = self
                    .extract
                    .iter()
                    .filter_map(|r| extract(answer.as_ref(), &r.source).map(|v| (r, v)))
                    .collect();
                match answer {
                    Some(v) => data.insert(self.id.clone(), v),
                    None => data.remove(&self.id),
                };
                // after the step's own value, as in the Lua plugin
                for (rule, v) in extracted {
                    data.insert(rule.target.clone(), v);
                }
                None
            }
            Err(e) => {
                log::warn!("{NAME}: step '{}' failed: {e}", self.id);
                match self.on_error {
                    OnError::Abort => {
                        let body = cjson_encode(&serde_json::json!({
                            "error": "composition step failed",
                            "step": self.id,
                            "message": e,
                        }));
                        return Some(Reply {
                            status: 502,
                            headers: vec![("content-type".into(), "application/json".into())],
                            body: format!("{body}\n"),
                        });
                    }
                    OnError::Fallback => {
                        let fb = match cjson_decode(self.fallback.as_bytes()) {
                            Some(v) if v != Value::Bool(false) => v,
                            _ => Value::String(self.fallback.clone()),
                        };
                        data.insert(self.id.clone(), fb);
                    }
                    OnError::Skip => {
                        data.remove(&self.id);
                    }
                }
                None
            }
        }
    }
}

/// An answer as the Lua plugin keeps it: decoded JSON, else the text
/// (cjson's `false` is no document for it); nothing when empty.
fn decode_answer(body: &[u8]) -> Option<Value> {
    if body.is_empty() {
        return None;
    }
    match cjson_decode(body) {
        Some(v) if v != Value::Bool(false) => Some(v),
        _ => Some(Value::String(String::from_utf8_lossy(body).into_owned())),
    }
}

/// A network error as lua-resty-http reports it.
pub(crate) fn describe(e: &reqwest::Error) -> String {
    if e.is_timeout() {
        return "timeout".into();
    }
    let mut source: Option<&dyn std::error::Error> = Some(e);
    let mut chain = String::new();
    while let Some(err) = source {
        if let Some(io) = err.downcast_ref::<std::io::Error>() {
            match io.kind() {
                std::io::ErrorKind::ConnectionRefused => return "connection refused".into(),
                std::io::ErrorKind::TimedOut => return "timeout".into(),
                _ => {}
            }
        }
        chain.push_str(&err.to_string());
        chain.push(' ');
        source = err.source();
    }
    if chain.contains("dns error") {
        // APISIX resolves names itself; NXDOMAIN, as it reports it
        return "failed to parse domain: failed to query the DNS server: dns server error: 3 name error"
            .into();
    }
    e.to_string()
}

/// `$ctx.<key>` then `$name` replaced, in two passes as the Lua plugin
/// does: the second also reads what the first put in.
fn substitute(s: &str, data: &Data, req: &RequestInfo, ctx: &PluginCtx) -> String {
    if !s.contains('$') {
        return s.to_string();
    }
    let stored = CTX_VAR.replace_all(s, |c: &regex::Captures| match data.get(&c[1]) {
        None => String::new(),
        Some(v @ (Value::Object(_) | Value::Array(_))) => cjson_encode(v),
        Some(v) => super::lua_tostring(v),
    });
    NGX_VAR
        .replace_all(&stored, |c: &regex::Captures| {
            if &c[1] == "ctx" {
                return "$ctx".to_string();
            }
            crate::vars::get(&c[1], req, ctx)
                .map(|v| v.into_owned())
                .unwrap_or_default()
        })
        .into_owned()
}

/// The Lua plugin's JSONPath: `$.a.b`; a number indexes an array from 1;
/// `a[*]` is the array `a` holds (ending the path: nothing is read from
/// its elements).
fn extract(data: Option<&Value>, path: &str) -> Option<Value> {
    let data = data?;
    let path = path
        .strip_prefix("$.")
        .or_else(|| path.strip_prefix('$'))
        .unwrap_or(path);
    let mut current = std::borrow::Cow::Borrowed(data);
    for seg in path.split('.').filter(|s| !s.is_empty()) {
        let next = match seg.strip_suffix("[*]").filter(|f| !f.is_empty()) {
            Some(field) => match current.as_object()?.get(field)? {
                // a new Lua table, written {} when empty (ipairs finds no
                // element in an object)
                Value::Array(a) if !a.is_empty() => Value::Array(a.clone()),
                Value::Array(_) | Value::Object(_) => Value::Object(Map::new()),
                _ => return None,
            },
            None => match (current.as_ref(), lua_tonumber(seg)) {
                (Value::Array(a), Some(i)) if i >= 1.0 && i.fract() == 0.0 => {
                    a.get(i as usize - 1)?.clone()
                }
                (Value::Object(m), None) => m.get(seg)?.clone(),
                _ => return None,
            },
        };
        current = std::borrow::Cow::Owned(next);
    }
    Some(current.into_owned())
}

/// Lua's `tonumber` of a path segment: decimal or `0x` hexadecimal.
fn lua_tonumber(s: &str) -> Option<f64> {
    let t = s.trim_matches(|c: char| c.is_ascii_whitespace());
    let (neg, digits) = match t.strip_prefix('-') {
        Some(d) => (true, d),
        None => (false, t),
    };
    if let Some(hex) = digits
        .strip_prefix("0x")
        .or_else(|| digits.strip_prefix("0X"))
    {
        let n = u64::from_str_radix(hex, 16).ok()? as f64;
        return Some(if neg { -n } else { n });
    }
    if !t.starts_with(|c: char| c.is_ascii_digit() || matches!(c, '.' | '-' | '+')) {
        return None;
    }
    t.parse::<f64>().ok().filter(|n| n.is_finite())
}

impl Plugin for ApiComposition {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        398
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        // Runs through access_io.
        Outcome::Reply(Reply::status_page(500))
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
        Box::pin(async move { Outcome::Reply(self.run(req, ctx).await) })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, http_response, http_server, Req, Seen};
    use serde_json::json;

    /// A service answering by path: /user, /text, /empty, /false,
    /// /status/<code>, else the path as JSON.
    fn service() -> (String, Seen) {
        let (addr, seen) = http_server(|raw| {
            let path = raw.split(' ').nth(1).unwrap_or("");
            let json = |b: Value| http_response(200, &[], &b.to_string());
            match path {
                "/user" => json(
                    json!({"user": {"id": "u1", "n": 0.5}, "items": [{"id": 7}, {"id": 8}],
                    "obj": {"a": 1}, "nil": null}),
                ),
                "/text" => http_response(200, &[], "plain"),
                "/empty" => http_response(200, &[], ""),
                "/false" => http_response(200, &[], "false"),
                p if p.starts_with("/status/") => {
                    http_response(p[8..11].parse().unwrap(), &[], r#"{"e":"x/y"}"#)
                }
                p => json(json!({ "path": p })),
            }
        });
        // 127.0.0.1 is private for the SSRF check: reached by name
        let base = format!("http://localhost:{}", addr.rsplit(':').next().unwrap());
        (base, seen)
    }

    fn run(conf: Value, req: Req) -> Reply {
        let p = ApiComposition::from_conf(&conf).unwrap();
        let mut ctx = PluginCtx::default();
        match block_on(p.access_io(&req.info(), &mut ctx, &Consumers::default())) {
            Outcome::Reply(r) => r,
            Outcome::Continue => panic!("api-composition always answers"),
        }
    }

    fn body(r: &Reply) -> Value {
        assert!(r.body.ends_with('\n'), "{:?}", r.body);
        serde_json::from_str(&r.body).unwrap()
    }

    #[test]
    fn variables_read_stored_values_then_nginx_variables() {
        let data: Data = serde_json::from_value(json!({"s": "a$uri", "n": 0.5, "nil": null,
            "t": {"k": "v/w"}, "e": [], "f": false}))
        .unwrap();
        let req = Req::get("/r?id=7");
        let ctx = PluginCtx::default();
        assert_eq!(
            substitute(
                "$ctx.s|$ctx.n|$ctx.nil|$ctx.t|$ctx.e|$ctx.f|$ctx.no|$ctx|$ctx.9|$1x|$arg_id|$nope",
                &data,
                &req.info(),
                &ctx
            ),
            r#"a/r|0.5|userdata: NULL|{"k":"v/w"}|[]|false||$ctx|$ctx.9|$1x|7|"#
        );
    }

    #[test]
    fn paths_as_the_lua_plugin_reads_them() {
        let doc = json!({"user": {"id": "u1"}, "items": [{"id": 7}, {"id": 8}], "obj": {"1": 2},
            "nil": null, "s": "x"});
        let at = |p: &str| extract(Some(&doc), p);
        assert_eq!(at("$.user.id"), Some(json!("u1")));
        assert_eq!(at("user.id"), Some(json!("u1")));
        assert_eq!(at("$.items[*]"), Some(json!([{"id": 7}, {"id": 8}])));
        assert_eq!(at("$.items[*].id"), None);
        assert_eq!(at("$.items.2.id"), Some(json!(8)));
        assert_eq!(at("$.items.0"), None);
        assert_eq!(at("$.obj.1"), None);
        // a new Lua table: cjson writes it {} when empty
        assert_eq!(at("$.obj[*]"), Some(json!({})));
        assert_eq!(extract(Some(&json!({"e": []})), "$.e[*]"), Some(json!({})));
        assert_eq!(extract(Some(&json!({"e": []})), "$.e"), Some(json!([])));
        assert_eq!(at("$.s[*]"), None);
        assert_eq!(at("$.nil"), Some(Value::Null));
        assert_eq!(at("$.nil.x"), None);
        assert_eq!(at("$"), Some(doc.clone()));
        assert_eq!(extract(Some(&json!("text")), "$"), Some(json!("text")));
        assert_eq!(extract(Some(&json!("text")), "$.a"), None);
        assert_eq!(extract(None, "$"), None);
    }

    #[test]
    fn steps_in_sequence_feed_each_other() {
        let (base, seen) = service();
        let r = run(
            json!({"steps": [
                {"id": "u", "uri": format!("{base}/user"),
                 "extract": [{"source": "$.user.id", "target": "uid"},
                    {"source": "$.items[*]", "target": "items"}]},
                {"id": "p", "uri": format!("{base}/p?u=$ctx.uid&id=$arg_id"), "method": "POST",
                 "headers": {"X-U": "$ctx.uid"}},
                {"id": "t", "uri": format!("{base}/text")},
                {"id": "e", "uri": format!("{base}/empty")},
                {"id": "f", "uri": format!("{base}/false")},
                {"id": "s", "uri": format!("{base}/status/500")}],
             "response_template": r#"{"uid": "$ctx.uid", "items": $ctx.items, "p": $ctx.p,
                "t": "$ctx.t", "e": "$ctx.e", "f": "$ctx.f", "s": $ctx.s}"#,
             "response_status": 201, "response_content_type": "application/vnd.x+json"}),
            Req::get("/r?id=9"),
        );
        assert_eq!(r.status, 201);
        assert_eq!(
            r.headers,
            vec![(
                "content-type".to_string(),
                "application/vnd.x+json".to_string()
            )]
        );
        assert_eq!(
            body(&r),
            json!({"uid": "u1", "items": [{"id": 7}, {"id": 8}], "p": {"path": "/p?u=u1&id=9"},
                "t": "plain", "e": "", "f": "false", "s": {"e": "x/y"}})
        );
        // cjson re-encodes the document (APISIX leaves `/` unescaped)
        assert!(
            r.body.contains(r#""p":{"path":"/p?u=u1&id=9"}"#),
            "{}",
            r.body
        );
        let seen = seen.lock().unwrap();
        let post = seen[1].to_ascii_lowercase();
        assert!(post.starts_with("post /p?u=u1&id=9 "), "{post}");
        for h in [
            "content-type: application/json",
            "x-u: u1",
            "content-length: 0",
        ] {
            assert!(post.contains(h), "{h} in {post}");
        }
    }

    #[test]
    fn parallel_steps_see_nothing_stored() {
        let (base, seen) = service();
        let r = run(
            json!({"execution": "parallel", "steps": [
                {"id": "u", "uri": format!("{base}/user"),
                 "extract": [{"source": "$.user.id", "target": "uid"}]},
                {"id": "p", "uri": format!("{base}/p?u=$ctx.uid")}]}),
            Req::get("/"),
        );
        assert_eq!(r.status, 200);
        let b = body(&r);
        assert_eq!(b["uid"], json!("u1"));
        assert_eq!(b["p"], json!({"path": "/p?u="}));
        assert_eq!(seen.lock().unwrap().len(), 2);
    }

    // Exercise the DNS error mapping without using the machine's resolver.
    #[test]
    fn a_name_with_an_address_still_goes_to_the_resolver() {
        use reqwest::dns::{Name, Resolve, Resolving};
        use std::sync::Arc;

        struct MissingName;
        impl Resolve for MissingName {
            fn resolve(&self, name: Name) -> Resolving {
                assert_eq!(name.as_str(), "10.0.0.1.invalid");
                Box::pin(async { Err(std::io::Error::from(std::io::ErrorKind::NotFound).into()) })
            }
        }

        let mut plugin = ApiComposition::from_conf(&json!({"steps": [
            {"id":"x", "uri":"http://10.0.0.1.invalid/x", "on_error":"abort"}
        ]}))
        .unwrap();
        plugin.steps[0].client = reqwest::Client::builder()
            .no_proxy()
            .dns_resolver(Arc::new(MissingName))
            .build()
            .unwrap();
        let response = block_on(plugin.run(&Req::get("/").info(), &PluginCtx::default()));
        assert_eq!(response.status, 502);
        let result = body(&response);
        assert_eq!(result["step"], json!("x"));
        assert_eq!(
            result["message"],
            "request failed: failed to parse domain: failed to query the DNS server: \
             dns server error: 3 name error"
        );
    }

    #[test]
    fn failures_skip_abort_or_fall_back() {
        let (base, seen) = service();
        let down = "http://localhost:1/x";
        let r = run(
            json!({"steps": [
                {"id": "a", "uri": down},
                {"id": "b", "uri": down, "on_error": "fallback", "fallback_value": "{\"d\": 1}"},
                {"id": "c", "uri": down, "on_error": "fallback", "fallback_value": "false"},
                {"id": "d", "uri": down, "on_error": "fallback"},
                {"id": "e", "uri": "$arg_nope", "on_error": "fallback", "fallback_value": "null"}]}),
            Req::get("/"),
        );
        assert_eq!(
            body(&r),
            json!({"b": {"d": 1}, "c": "false", "d": "", "e": null})
        );
        let r = run(
            json!({"steps": [{"id": "a", "uri": down, "on_error": "fallback", "fallback_value": "[]"}]}),
            Req::get("/"),
        );
        assert_eq!(r.body, "{\"a\":[]}\n");

        let abort = |uri: &str| {
            let r = run(
                json!({"steps": [
                    {"id": "x", "uri": uri, "on_error": "abort"},
                    {"id": "after", "uri": format!("{base}/after")}]}),
                Req::get("/"),
            );
            assert_eq!(r.status, 502);
            assert_eq!(
                r.headers,
                vec![("content-type".to_string(), "application/json".to_string())]
            );
            let b = body(&r);
            assert_eq!(b["error"], json!("composition step failed"));
            assert_eq!(b["step"], json!("x"));
            b["message"].as_str().unwrap().to_string()
        };
        assert_eq!(abort(down), "request failed: connection refused");
        assert_eq!(
            abort("http://10.0.0.1/x"),
            "SSRF protection: private IP blocked"
        );
        assert_eq!(abort("$arg_nope"), "empty URI");
        assert_eq!(abort("ftp://x/y"), "request failed: bad uri: ftp://x/y");
        assert!(seen.lock().unwrap().is_empty(), "abort stops the steps");

        let slow = http_server(|_| {
            std::thread::sleep(Duration::from_millis(500));
            http_response(200, &[], "{}")
        })
        .0;
        let slow = format!("http://localhost:{}/", slow.rsplit(':').next().unwrap());
        let r = run(
            json!({"steps": [{"id": "x", "uri": slow, "timeout": 100, "on_error": "abort"}]}),
            Req::get("/"),
        );
        assert_eq!(body(&r)["message"], json!("request failed: timeout"));
    }

    #[test]
    fn templates_that_are_not_json_are_sent_as_they_are() {
        let (base, _) = service();
        let r = run(
            json!({"steps": [{"id": "u", "uri": format!("{base}/user")}],
                "response_template": "id=$ctx.x $uri", "response_content_type": "text/plain"}),
            Req::get("/r"),
        );
        assert_eq!(r.body, "id= /r\n");
        let r = run(
            json!({"steps": [{"id": "e", "uri": format!("{base}/empty")}]}),
            Req::get("/"),
        );
        assert_eq!(r.body, "{}\n");
    }

    #[test]
    fn configurations_are_checked() {
        let bad = |c: Value| ApiComposition::from_conf(&c).is_err();
        let step = json!({"id": "a", "uri": "http://x"});
        assert!(bad(json!({})));
        assert!(bad(json!({"steps": []})));
        assert!(bad(json!({"steps": [{"id": "", "uri": "http://x"}]})));
        assert!(bad(json!({"steps": [{"id": "a"}]})));
        assert!(bad(
            json!({"steps": [{"id": "a", "uri": "http://x", "method": "TRACE"}]})
        ));
        assert!(bad(
            json!({"steps": [{"id": "a", "uri": "http://x", "timeout": 99}]})
        ));
        assert!(bad(
            json!({"steps": [{"id": "a", "uri": "http://x", "on_error": "retry"}]})
        ));
        assert!(bad(
            json!({"steps": [{"id": "a", "uri": "http://x", "headers": {"X": 1}}]})
        ));
        assert!(bad(json!({"steps": [step], "execution": "async"})));
        assert!(bad(json!({"steps": [step], "response_status": 99})));
        assert!(!bad(
            json!({"steps": [step], "execution": "parallel", "response_status": 599})
        ));
    }

    /// An HTTPS service with a self-signed certificate for localhost.
    fn https_service() -> String {
        use openssl::ssl::{SslAcceptor, SslMethod};
        use std::io::{Read, Write};
        let (cert, key) = crate::tls::testcert::self_signed(&["localhost"]);
        let mut acceptor = SslAcceptor::mozilla_intermediate_v5(SslMethod::tls()).unwrap();
        acceptor
            .set_certificate(&openssl::x509::X509::from_pem(cert.as_bytes()).unwrap())
            .unwrap();
        acceptor
            .set_private_key(&openssl::pkey::PKey::private_key_from_pem(key.as_bytes()).unwrap())
            .unwrap();
        let acceptor = acceptor.build();
        let l = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let port = l.local_addr().unwrap().port();
        std::thread::spawn(move || {
            for c in l.incoming().flatten() {
                let Ok(mut tls) = acceptor.accept(c) else {
                    continue;
                };
                let mut buf = [0u8; 4096];
                let _ = tls.read(&mut buf);
                let body = r#"{"ok":true}"#;
                let _ = write!(
                    tls,
                    "HTTP/1.1 200 OK\r\ncontent-type: application/json\r\ncontent-length: {}\r\nconnection: close\r\n\r\n{body}",
                    body.len()
                );
                let _ = tls.shutdown();
            }
        });
        // 127.0.0.1 is private for the SSRF check: reached by name
        format!("https://localhost:{port}/x")
    }

    #[test]
    fn certificates_are_checked_unless_turned_off() {
        let uri = https_service();
        let conf = |extra: Value| {
            let mut c = json!({"steps": [{"id": "s", "uri": uri, "on_error": "abort"}]});
            c.as_object_mut()
                .unwrap()
                .extend(extra.as_object().unwrap().clone());
            c
        };
        let refused = run(conf(json!({})), Req::get("/"));
        assert_eq!(refused.status, 502, "{}", refused.body);
        assert_eq!(body(&refused)["step"], "s");
        let allowed = run(conf(json!({"ssl_verify": false})), Req::get("/"));
        assert_eq!(allowed.status, 200, "{}", allowed.body);
        assert_eq!(body(&allowed)["s"], json!({"ok": true}), "{}", allowed.body);
    }

    #[test]
    fn review_json_abort_type() {
        let reply = run(
            json!({"steps":[{"id":"x","uri":"$arg_missing","on_error":"abort"}]}),
            Req::get("/"),
        );
        assert_eq!(reply.status, 502);
        assert!(serde_json::from_str::<Value>(&reply.body).is_ok());
        assert!(reply
            .headers
            .iter()
            .any(|(k, v)| k.eq_ignore_ascii_case("content-type")
                && v.starts_with("application/json")));
    }

    #[test]
    fn review_composition_request_content_type() {
        let (base, seen) = service();
        let reply = run(
            json!({"steps":[{"id":"x","uri":format!("{base}/p"),"method":"POST","body":"{}",
            "headers":{"content-type":"application/json"}}]}),
            Req::get("/"),
        );
        assert_eq!(reply.status, 200);
        let sent = seen.lock().unwrap()[0].to_lowercase();
        assert_eq!(sent.matches("content-type:").count(), 1);
    }
}
