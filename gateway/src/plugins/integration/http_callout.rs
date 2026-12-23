// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `http-callout` (FuseOne's own, wave 2), ported from `custom-plugins/`:
//! calls an external service before proxying and copies fields of its
//! JSON answer into request headers (`extract`).
//!
//! Errors are ignored by default; `exit_on_error` answers on any failure,
//! `exit_on_status` only on the listed statuses (then network failures are
//! ignored). `fire_and_forget` sends the call in the background. As in the
//! Lua plugin, a URL whose host holds a private IPv4 address is refused
//! (a network error); host names are not resolved for that check.

use super::{jsonpath, lua_tostring, substitute};
use crate::plugins::{
    invalid, parse, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use regex::Regex;
use serde::Deserialize;
use serde_json::Value;
use std::collections::HashMap;
use std::sync::{Arc, LazyLock, Mutex};
use std::time::{Duration, Instant};

const NAME: &str = "http-callout";

/// Answers kept (Lua: a 512-entry LRU per nginx worker).
const CACHE_SIZE: usize = 512;

static HOST: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"https?://([^/:]+)").unwrap());
static IPV4: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"([0-9]+)\.([0-9]+)\.([0-9]+)\.([0-9]+)").unwrap());

/// Answers cached by method and URL, shared by every route.
type Cached = HashMap<String, (Arc<Answer>, Instant)>;
static CACHE: LazyLock<Mutex<Cached>> = LazyLock::new(Default::default);

fn three_seconds() -> i64 {
    3000
}
fn yes() -> bool {
    true
}

#[derive(Deserialize)]
struct Extract {
    source: String,
    target_header: String,
}

#[derive(Deserialize)]
struct Conf {
    uri: String,
    method: Option<String>,
    #[serde(default)]
    headers: serde_json::Map<String, Value>,
    body: Option<String>,
    #[serde(default = "three_seconds")]
    connect_timeout: i64,
    #[serde(default = "three_seconds")]
    read_timeout: i64,
    #[serde(default = "three_seconds")]
    send_timeout: i64,
    timeout: Option<i64>,
    #[serde(default = "yes")]
    ssl_verify: bool,
    #[serde(default = "yes")]
    keepalive: bool,
    #[serde(default)]
    extract: Vec<Extract>,
    #[serde(default)]
    exit_on_error: bool,
    #[serde(default)]
    exit_on_status: Vec<i64>,
    error_status: Option<i64>,
    error_message: Option<String>,
    #[serde(default)]
    fire_and_forget: bool,
    #[serde(default)]
    cache_ttl: i64,
}

pub struct HttpCallout {
    uri: String,
    method: reqwest::Method,
    headers: Vec<(String, String)>,
    body: Option<String>,
    extract: Vec<Extract>,
    exit_on_error: bool,
    exit_on_status: Vec<u16>,
    error_status: u16,
    error_message: String,
    fire_and_forget: bool,
    cache_ttl: Duration,
    client: reqwest::Client,
}

/// What the service answered.
struct Answer {
    status: u16,
    body: String,
}

fn ranged(name: &str, v: i64, min: i64, max: i64) -> Result<i64, BuildError> {
    if v < min || v > max {
        return Err(invalid(
            NAME,
            format!("{name} must be between {min} and {max}"),
        ));
    }
    Ok(v)
}

impl HttpCallout {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let method = match c.method.as_deref().unwrap_or("GET") {
            m @ ("GET" | "POST" | "PUT" | "DELETE" | "PATCH" | "HEAD") => {
                reqwest::Method::from_bytes(m.as_bytes()).expect("a valid method")
            }
            other => return Err(invalid(NAME, format!("method {other:?} is not supported"))),
        };
        let connect = ranged("connect_timeout", c.connect_timeout, 100, 30_000)?;
        let read = ranged("read_timeout", c.read_timeout, 100, 60_000)?;
        let send = ranged("send_timeout", c.send_timeout, 100, 30_000)?;
        if let Some(t) = c.timeout {
            // only checked: the three timeouts always have a value
            ranged("timeout", t, 100, 60_000)?;
        }
        let error_status = ranged("error_status", c.error_status.unwrap_or(503), 400, 599)? as u16;
        let mut exit_on_status = Vec::new();
        for s in c.exit_on_status {
            exit_on_status.push(ranged("exit_on_status", s, 100, 599)? as u16);
        }
        if c.cache_ttl < 0 {
            return Err(invalid(NAME, "cache_ttl must not be negative"));
        }
        let headers = c
            .headers
            .iter()
            .map(|(k, v)| (k.clone(), lua_tostring(v)))
            .collect();
        let client = reqwest::Client::builder()
            .connect_timeout(Duration::from_millis(connect as u64))
            .read_timeout(Duration::from_millis(read as u64))
            // a bound on the whole call, sending included
            .timeout(Duration::from_millis((connect + send + read) as u64))
            .redirect(reqwest::redirect::Policy::none())
            .no_proxy()
            .danger_accept_invalid_certs(!c.ssl_verify)
            .pool_max_idle_per_host(if c.keepalive { usize::MAX } else { 0 })
            .build()
            .map_err(|e| invalid(NAME, e))?;
        Ok(HttpCallout {
            uri: c.uri,
            method,
            headers,
            body: c.body,
            extract: c.extract,
            exit_on_error: c.exit_on_error,
            exit_on_status,
            error_status,
            error_message: c
                .error_message
                .unwrap_or_else(|| "External service unavailable".into()),
            fire_and_forget: c.fire_and_forget,
            cache_ttl: Duration::from_secs(c.cache_ttl as u64),
            client,
        })
    }
}

/// The Lua plugin's SSRF check: the first `a.b.c.d` in the URL's host
/// falls in a private, loopback, link-local or unspecified IPv4 range.
pub(crate) fn private_target(uri: &str) -> bool {
    let Some(host) = HOST.captures(uri).and_then(|c| c.get(1)) else {
        return false;
    };
    let Some(octets) = IPV4.captures(host.as_str()) else {
        return false;
    };
    private_ipv4([&octets[1], &octets[2], &octets[3], &octets[4]])
}

/// Whether the four decimal octets (not range-checked, as in the Lua
/// plugins) fall in a private, loopback, link-local or unspecified range.
pub(crate) fn private_ipv4(octets: [&str; 4]) -> bool {
    let o = |i: usize| octets[i].parse::<f64>().unwrap_or(f64::INFINITY);
    let num = o(0) * 16_777_216.0 + o(1) * 65_536.0 + o(2) * 256.0 + o(3);
    let ip = |a: f64, b: f64, c: f64, d: f64| a * 16_777_216.0 + b * 65_536.0 + c * 256.0 + d;
    [
        (ip(127., 0., 0., 0.), ip(127., 255., 255., 255.)),
        (ip(10., 0., 0., 0.), ip(10., 255., 255., 255.)),
        (ip(172., 16., 0., 0.), ip(172., 31., 255., 255.)),
        (ip(192., 168., 0., 0.), ip(192., 168., 255., 255.)),
        (ip(169., 254., 0., 0.), ip(169., 254., 255., 255.)),
        (ip(0., 0., 0., 0.), ip(0., 255., 255., 255.)),
    ]
    .iter()
    .any(|(low, high)| num >= *low && num <= *high)
}

impl HttpCallout {
    fn request(
        &self,
        uri: &str,
        headers: &[(String, String)],
        body: Option<String>,
    ) -> reqwest::RequestBuilder {
        let mut call = self
            .client
            .request(self.method.clone(), uri)
            .header("Content-Type", "application/json");
        for (k, v) in headers {
            match (
                reqwest::header::HeaderName::from_bytes(k.as_bytes()),
                reqwest::header::HeaderValue::from_str(v),
            ) {
                (Ok(name), Ok(value)) => {
                    let mut map = reqwest::header::HeaderMap::new();
                    map.insert(name, value);
                    call = call.headers(map);
                }
                _ => log::warn!("{NAME}: header {k} is not valid: not sent"),
            }
        }
        match body {
            Some(b) => call = call.body(b),
            // lua-resty-http frames these with an empty body
            None if matches!(self.method.as_str(), "POST" | "PUT" | "PATCH") => {
                call = call.header("Content-Length", "0")
            }
            None => {}
        }
        call
    }

    /// The service's answer, or the network error.
    async fn call(&self, req: &RequestInfo<'_>, ctx: &PluginCtx) -> Result<Arc<Answer>, String> {
        let uri = substitute(&self.uri, req, ctx);
        if private_target(&uri) {
            log::error!("{NAME}: SSRF blocked - callout to a private IP: {uri}");
            return Err("Callout to private IP addresses is not allowed".into());
        }
        let key = format!("{}:{uri}", self.method);
        let caching = !self.cache_ttl.is_zero();
        if caching {
            let cache = CACHE.lock().unwrap();
            if let Some((answer, until)) = cache.get(&key) {
                if *until > Instant::now() {
                    return Ok(answer.clone());
                }
            }
        }
        let headers: Vec<(String, String)> = self
            .headers
            .iter()
            .map(|(k, v)| (k.clone(), substitute(v, req, ctx)))
            .collect();
        let body = self.body.as_deref().map(|b| substitute(b, req, ctx));
        let res = self
            .request(&uri, &headers, body)
            .send()
            .await
            .map_err(|e| e.to_string())?;
        let status = res.status().as_u16();
        let body = res.text().await.map_err(|e| e.to_string())?;
        if status >= 400 {
            log::warn!("{NAME}: external call to {uri} returned {status}");
        }
        let answer = Arc::new(Answer { status, body });
        if caching && (200..300).contains(&status) {
            let mut cache = CACHE.lock().unwrap();
            if cache.len() >= CACHE_SIZE {
                let now = Instant::now();
                cache.retain(|_, (_, until)| *until > now);
                if cache.len() >= CACHE_SIZE {
                    // the entry closest to expiry makes room
                    if let Some(k) = cache
                        .iter()
                        .min_by_key(|(_, (_, u))| *u)
                        .map(|(k, _)| k.clone())
                    {
                        cache.remove(&k);
                    }
                }
            }
            cache.insert(key, (answer.clone(), Instant::now() + self.cache_ttl));
        }
        Ok(answer)
    }

    fn exit(&self) -> Outcome {
        Outcome::Reply(Reply::message(self.error_status, &self.error_message))
    }

    async fn run(&self, req: &RequestInfo<'_>, ctx: &mut PluginCtx) -> Outcome {
        if self.fire_and_forget {
            let uri = substitute(&self.uri, req, ctx);
            if private_target(&uri) {
                log::error!("{NAME}: SSRF blocked (fire-and-forget) - {uri}");
                return Outcome::Continue;
            }
            // the Lua plugin sends these headers without substitution
            let call = self.request(
                &uri,
                &self.headers,
                self.body.as_deref().map(|b| substitute(b, req, ctx)),
            );
            tokio::spawn(async move {
                match call.send().await {
                    Ok(res) => {
                        log::info!("{NAME} (fire-and-forget): {uri} returned {}", res.status())
                    }
                    Err(e) => log::error!("{NAME} (fire-and-forget): request to {uri} failed: {e}"),
                }
            });
            return Outcome::Continue;
        }
        let status_mode = !self.exit_on_status.is_empty();
        let answer = match self.call(req, ctx).await {
            Ok(a) => a,
            Err(e) => {
                if status_mode {
                    log::warn!("{NAME}: connection error ignored (exit_on_status mode): {e}");
                    return Outcome::Continue;
                }
                if self.exit_on_error {
                    return self.exit();
                }
                log::warn!("{NAME}: continuing despite error: {e}");
                return Outcome::Continue;
            }
        };
        if answer.status >= 400 {
            if status_mode {
                if self.exit_on_status.contains(&answer.status) {
                    return self.exit();
                }
            } else if self.exit_on_error {
                return self.exit();
            }
        }
        if self.extract.is_empty() {
            return Outcome::Continue;
        }
        let Ok(decoded) = serde_json::from_str::<Value>(&answer.body) else {
            log::warn!("{NAME}: failed to decode callout response as JSON");
            return Outcome::Continue;
        };
        if decoded == Value::Bool(false) {
            // cjson's false is not a decoded document for the Lua plugin
            return Outcome::Continue;
        }
        for rule in &self.extract {
            if let Some(v) = jsonpath(&decoded, &rule.source) {
                ctx.set_request_header(&rule.target_header, &[lua_tostring(v)]);
            }
        }
        Outcome::Continue
    }
}

impl Plugin for HttpCallout {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        405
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
        Box::pin(self.run(req, ctx))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, http_response, http_server, Req};
    use serde_json::json;

    /// A service answering by path: /status/<code>, /notjson, else a JSON
    /// document.
    fn service() -> (String, crate::plugins::testutil::Seen) {
        http_server(|raw| {
            let path = raw.split(' ').nth(1).unwrap_or("");
            if let Some(code) = path.strip_prefix("/status/") {
                return http_response(code[..3].parse().unwrap(), &[], r#"{"error":"no"}"#);
            }
            if path == "/notjson" {
                return http_response(200, &[], "hello");
            }
            http_response(
                200,
                &[("content-type", "application/json")],
                &json!({"user": {"id": "u1"}, "items": [{"id": 7}], "n": 5, "nil": null,
                        "path": path})
                .to_string(),
            )
        })
    }

    fn run(conf: Value, req: Req) -> (Outcome, PluginCtx) {
        let p = HttpCallout::from_conf(&conf).unwrap();
        let mut ctx = PluginCtx::default();
        let out = block_on(p.access_io(&req.info(), &mut ctx, &Consumers::default()));
        (out, ctx)
    }

    fn header(ctx: &PluginCtx, name: &str) -> Option<String> {
        ctx.set_headers
            .iter()
            .find(|(k, _)| k == name)
            .map(|(_, v)| v.clone())
    }

    #[test]
    fn private_targets_as_the_lua_check_sees_them() {
        for uri in [
            "http://10.1.2.3/x",
            "https://127.0.0.1:8080/",
            "http://a.192.168.0.1.nip.io/",
            "http://172.20.0.1",
            "ftp://x?u=http://169.254.169.254/",
        ] {
            assert!(private_target(uri), "{uri}");
        }
        for uri in [
            "http://8.8.8.8/",
            "http://localhost/",
            "http://[::1]/",
            "http://127.1/",
            "http://172.32.0.1/",
            "http://999.0.0.1/",
            "10.0.0.1",
        ] {
            assert!(!private_target(uri), "{uri}");
        }
    }

    #[test]
    fn answers_are_copied_into_request_headers() {
        let (addr, seen) = service();
        // 127.0.0.1 is private for the SSRF check: the service is reached by name
        let base = format!("http://localhost:{}", addr.rsplit(':').next().unwrap());
        let (out, ctx) = run(
            json!({"uri": format!("{base}/ok?id=$arg_id"), "headers": {"X-T": "$http_x_t", "X-N": 5},
                "extract": [{"source": "$.user.id", "target_header": "X-User"},
                    {"source": "$.items[*].id", "target_header": "X-Item"},
                    {"source": "$.nil", "target_header": "X-Nil"},
                    {"source": "$.nope", "target_header": "X-Nope"}]}),
            Req::get("/r?id=9").header("x-t", "acme"),
        );
        assert_eq!(out, Outcome::Continue);
        assert_eq!(header(&ctx, "X-User").as_deref(), Some("u1"));
        assert_eq!(header(&ctx, "X-Item").as_deref(), Some("7"));
        assert_eq!(header(&ctx, "X-Nil").as_deref(), Some("userdata: NULL"));
        assert_eq!(header(&ctx, "X-Nope"), None);
        let raw = seen.lock().unwrap()[0].to_ascii_lowercase();
        assert!(raw.starts_with("get /ok?id=9 "), "{raw}");
        for h in ["content-type: application/json", "x-t: acme", "x-n: 5"] {
            assert!(raw.contains(h), "{h} in {raw}");
        }
    }

    #[test]
    fn the_three_error_modes() {
        let (addr, _) = service();
        let base = format!("http://localhost:{}", addr.rsplit(':').next().unwrap());
        let down = "http://localhost:1/x";
        let status = |out: Outcome| match out {
            Outcome::Reply(r) => Some((r.status, r.body)),
            Outcome::Continue => None,
        };
        let msg = |s: u16, m: &str| Some((s, format!("{{\"message\":\"{m}\"}}\n")));
        // default: everything is ignored
        assert_eq!(
            status(run(json!({"uri": format!("{base}/status/500")}), Req::get("/")).0),
            None
        );
        assert_eq!(status(run(json!({"uri": down}), Req::get("/")).0), None);
        // exit_on_error: any failure
        let e = |uri: &str| json!({"uri": uri, "exit_on_error": true});
        assert_eq!(
            status(run(e(&format!("{base}/status/500")), Req::get("/")).0),
            msg(503, "External service unavailable")
        );
        assert_eq!(
            status(run(e(down), Req::get("/")).0),
            msg(503, "External service unavailable")
        );
        assert_eq!(
            status(run(e("http://10.0.0.1/x"), Req::get("/")).0),
            msg(503, "External service unavailable")
        );
        // exit_on_status: only those statuses; network failures ignored
        let s = |uri: &str| {
            json!({"uri": uri, "exit_on_status": [401], "exit_on_error": true,
            "error_status": 401, "error_message": "nope"})
        };
        assert_eq!(
            status(run(s(&format!("{base}/status/401")), Req::get("/")).0),
            msg(401, "nope")
        );
        assert_eq!(
            status(run(s(&format!("{base}/status/500")), Req::get("/")).0),
            None
        );
        assert_eq!(status(run(s(down), Req::get("/")).0), None);
    }

    #[test]
    fn answers_can_be_cached() {
        let (addr, seen) = service();
        let base = format!("http://localhost:{}", addr.rsplit(':').next().unwrap());
        let conf = json!({"uri": format!("{base}/cached?id=$arg_id"), "cache_ttl": 60,
            "extract": [{"source": "$.path", "target_header": "X-P"}]});
        for _ in 0..2 {
            let (_, ctx) = run(conf.clone(), Req::get("/?id=1"));
            assert_eq!(header(&ctx, "X-P").as_deref(), Some("/cached?id=1"));
        }
        assert_eq!(seen.lock().unwrap().len(), 1);
        run(conf, Req::get("/?id=2"));
        assert_eq!(seen.lock().unwrap().len(), 2);
    }

    #[test]
    fn configurations_are_checked() {
        let bad = |c: Value| HttpCallout::from_conf(&c).is_err();
        assert!(bad(json!({})));
        assert!(bad(json!({"uri": "http://x", "method": "TRACE"})));
        assert!(bad(json!({"uri": "http://x", "connect_timeout": 50})));
        assert!(bad(json!({"uri": "http://x", "error_status": 302})));
        assert!(bad(json!({"uri": "http://x", "exit_on_status": [99]})));
        assert!(!bad(json!({"uri": "http://x", "timeout": 1000})));
    }
}
