// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `http-callout` (FuseOne's own, wave 2), ported from `custom-plugins/`:
//! calls an external service before proxying and copies fields of its
//! JSON answer into request headers (`extract`) or context variables
//! (`variables`, read by later plugins as `$ctx_<name>`).
//!
//! Errors are ignored by default; `exit_on_error` answers on any failure
//! (or, with `error_condition`, on the answers the condition holds for;
//! `ignore_timeouts` then lets timeouts through), `exit_on_status` only on
//! the listed statuses (then network failures are ignored).
//! `timeout` sets the connect, send and read timeouts not given on their
//! own. `fire_and_forget` sends the call in the background. As in the Lua
//! plugin, a URL whose host holds a private IPv4 address is refused (a
//! network error); host names are not resolved for that check.
//!
//! Each call leaves an event (see [`CalloutEvent`]): in the request's log
//! store record, as a JSON line on the `fuseone_gw::callout` log target,
//! and in `fuseone_gw_callout_total{route,outcome}`.

use super::{jsonpath, lua_tostring};
use crate::expr::Expr;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply,
    RequestInfo, ResponseFuture, ResponseHeader,
};
use regex::Regex;
use schemars::JsonSchema;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::cell::OnceCell;
use std::collections::HashMap;
use std::sync::{Arc, LazyLock, Mutex};
use std::time::{Duration, Instant};

const NAME: &str = "http-callout";

/// Answers kept (Lua: a 512-entry LRU per nginx worker).
const CACHE_SIZE: usize = 512;

/// Characters of a rejecting answer's body kept in its event.
const EVENT_BODY: usize = 256;

/// Events kept for one request: a route calling out in a loop of flows
/// does not grow its record without end.
const EVENTS_KEPT: usize = 16;

static VARIABLE: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"^[A-Za-z0-9_]{1,64}$").unwrap());

static HOST: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"https?://([^/:]+)").unwrap());
static IPV4: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"([0-9]+)\.([0-9]+)\.([0-9]+)\.([0-9]+)").unwrap());

/// Answers cached per route and per call: the key is a digest of the route,
/// the method, the URL and the headers and body as sent, so two requests
/// share an answer only when the service got the same call from the same
/// route.
type Cached = HashMap<[u8; 32], (Arc<Answer>, Instant)>;
static CACHE: LazyLock<Mutex<Cached>> = LazyLock::new(Default::default);

fn three_seconds() -> i64 {
    3000
}
fn yes() -> bool {
    true
}

#[derive(Deserialize, JsonSchema)]
struct Extract {
    source: String,
    target_header: String,
}

#[derive(Deserialize, JsonSchema)]
struct Variable {
    name: String,
    source: String,
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    uri: String,
    #[schemars(extend("enum" = ["GET", "POST", "PUT", "DELETE", "PATCH", "HEAD"], "default" = "GET"))]
    method: Option<String>,
    #[serde(default)]
    headers: serde_json::Map<String, Value>,
    body: Option<String>,
    /// Milliseconds; `timeout`, or 3000, when not given.
    #[schemars(range(min = 100, max = 30000))]
    connect_timeout: Option<i64>,
    /// Milliseconds; `timeout`, or 3000, when not given.
    #[schemars(range(min = 100, max = 60000))]
    read_timeout: Option<i64>,
    /// Milliseconds; `timeout`, or 3000, when not given.
    #[schemars(range(min = 100, max = 30000))]
    send_timeout: Option<i64>,
    /// Milliseconds, for the timeouts not given, each up to its maximum.
    #[schemars(range(min = 100, max = 60000))]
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
    #[schemars(range(min = 400, max = 599), extend("default" = 503))]
    error_status: Option<i64>,
    error_message: Option<String>,
    #[serde(default)]
    fire_and_forget: bool,
    #[serde(default)]
    cache_ttl: i64,
    error_condition: Option<Value>,
    #[serde(default)]
    ignore_timeouts: bool,
    #[serde(default)]
    variables: Vec<Variable>,
    #[schemars(extend("enum" = ["request", "response", "log"], "default" = "request"))]
    phase: Option<String>,
    #[serde(default = "body_size")]
    #[schemars(range(min = 1, max = 10485760))]
    max_body_size: i64,
}

fn body_size() -> i64 {
    65_536
}

/// When the callout runs.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Phase {
    /// Before proxying (the default).
    Request,
    /// Once the upstream answered, before the answer is sent.
    Response,
    /// After the answer was sent, in the background.
    Log,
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
    ssl_verify: bool,
    client: reqwest::Client,
    error_condition: Option<Expr>,
    ignore_timeouts: bool,
    variables: Vec<Variable>,
    /// The configured URL as events show it.
    event_url: String,
    phase: Phase,
    max_body_size: usize,
    /// The templates send the request's or the response's body.
    reads_request_body: bool,
    reads_response_body: bool,
}

/// What the service answered.
struct Answer {
    status: u16,
    /// Header names lowercased.
    headers: Vec<(String, String)>,
    body: String,
}

/// Why a call got no answer.
struct Failure {
    error: String,
    timeout: bool,
}

impl From<String> for Failure {
    fn from(error: String) -> Self {
        Failure {
            error,
            timeout: false,
        }
    }
}

impl From<reqwest::Error> for Failure {
    /// The error and its causes, without the URL called (its query may hold
    /// secrets).
    fn from(e: reqwest::Error) -> Self {
        let timeout = e.is_timeout();
        let e = e.without_url();
        let mut error = e.to_string();
        let mut cause = std::error::Error::source(&e);
        while let Some(c) = cause {
            error.push_str(": ");
            error.push_str(&c.to_string());
            cause = c.source();
        }
        Failure { error, timeout }
    }
}

/// What one call did, as the log store record, the log line and the metric
/// show it. `event` is `ok` (an answer the rules let through), `rejected`
/// (the request was answered with `rejected_with`), `failed` (no answer,
/// and the request was answered), `failed_ignored` (no answer, and
/// `swallowed_by` let the request through) or `dispatched` (sent in the
/// background).
#[derive(Debug, Clone, PartialEq, Serialize)]
pub struct CalloutEvent {
    pub event: &'static str,
    /// The configured URL, without its query, fragment and credentials.
    pub url: String,
    pub duration_ms: f64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub status: Option<u16>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub cached: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub rejected_with: Option<u16>,
    /// The rejecting answer's body, spaces collapsed, cut at 256 characters.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub body: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub timeout: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub swallowed_by: Option<&'static str>,
}

impl CalloutEvent {
    fn new(event: &'static str, url: &str, started: Instant) -> Self {
        CalloutEvent {
            event,
            url: url.to_string(),
            duration_ms: (started.elapsed().as_secs_f64() * 1e6).round() / 1e3,
            status: None,
            cached: false,
            rejected_with: None,
            body: None,
            error: None,
            timeout: false,
            swallowed_by: None,
        }
    }

    fn failure(event: &'static str, url: &str, started: Instant, f: &Failure) -> Self {
        CalloutEvent {
            error: Some(event_body(&f.error)),
            timeout: f.timeout,
            ..Self::new(event, url, started)
        }
    }
}

/// A text as events keep it: spaces collapsed, at most 256 characters
/// (then `...[truncated]`). It stops reading there, whatever the length.
pub(crate) fn event_body(s: &str) -> String {
    let mut out = String::new();
    let mut kept = 0;
    let mut space = false;
    for c in s.chars() {
        if c.is_whitespace() {
            space = kept > 0;
            continue;
        }
        let cost = if space { 2 } else { 1 };
        if kept + cost > EVENT_BODY {
            out.push_str("...[truncated]");
            break;
        }
        if space {
            out.push(' ');
            space = false;
        }
        out.push(c);
        kept += cost;
    }
    out
}

/// A URL (or template) without its fragment, query and credentials, which
/// may hold secrets: scheme, host and path are what tells calls apart.
pub(crate) fn safe_url(url: &str) -> String {
    let mut u = url.split('#').next().unwrap_or_default().to_string();
    if let Some(q) = u.find('?') {
        u.truncate(q);
        u.push_str("?<omitted>");
    }
    if let Some(scheme) = u.find("//") {
        let start = scheme + 2;
        let end = u[start..].find('/').map_or(u.len(), |i| start + i);
        if let Some(at) = u[start..end].rfind('@') {
            u.replace_range(start..start + at, "<omitted>");
        }
    }
    u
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
        // As the Lua plugin meant: `timeout` sets the timeouts not given
        // on their own, each up to its maximum; 3 s without either.
        let common = match c.timeout {
            Some(t) => Some(ranged("timeout", t, 100, 60_000)?),
            None => None,
        };
        let timeout = |name: &str, own: Option<i64>, max: i64| match own {
            Some(v) => ranged(name, v, 100, max),
            None => Ok(common.map_or(three_seconds(), |t| t.min(max))),
        };
        let connect = timeout("connect_timeout", c.connect_timeout, 30_000)?;
        let read = timeout("read_timeout", c.read_timeout, 60_000)?;
        let send = timeout("send_timeout", c.send_timeout, 30_000)?;
        let error_status = ranged("error_status", c.error_status.unwrap_or(503), 400, 599)? as u16;
        let mut exit_on_status = Vec::new();
        for s in c.exit_on_status {
            exit_on_status.push(ranged("exit_on_status", s, 100, 599)? as u16);
        }
        if c.cache_ttl < 0 {
            return Err(invalid(NAME, "cache_ttl must not be negative"));
        }
        let error_condition = match &c.error_condition {
            Some(_) if !exit_on_status.is_empty() => {
                return Err(invalid(
                    NAME,
                    "error_condition and exit_on_status cannot be used together",
                ))
            }
            Some(rule) => Some(
                Expr::compile(rule).map_err(|e| invalid(NAME, format!("error_condition: {e}")))?,
            ),
            None => None,
        };
        let phase = match c.phase.as_deref().unwrap_or("request") {
            "request" => Phase::Request,
            "response" => Phase::Response,
            "log" => Phase::Log,
            other => {
                return Err(invalid(
                    NAME,
                    format!("phase {other:?}: request, response or log"),
                ))
            }
        };
        if phase == Phase::Log
            && (c.exit_on_error
                || !exit_on_status.is_empty()
                || c.error_condition.is_some()
                || !c.extract.is_empty()
                || !c.variables.is_empty())
        {
            return Err(invalid(
                NAME,
                "the log phase runs after the response: exit_on_error, exit_on_status, \
                 error_condition, extract and variables do not apply",
            ));
        }
        let max_body_size = ranged("max_body_size", c.max_body_size, 1, 10 << 20)? as usize;
        let templates = || {
            std::iter::once(c.uri.as_str())
                .chain(c.body.as_deref())
                .chain(c.headers.values().filter_map(|v| v.as_str()))
        };
        let reads = |var: &str| templates().any(|t| super::references(t, var));
        let reads_request_body = reads("request_body");
        let reads_response_body = phase == Phase::Log && reads("response_body");
        if let Some(v) = c.variables.iter().find(|v| !VARIABLE.is_match(&v.name)) {
            return Err(invalid(
                NAME,
                format!(
                    "variable name {:?}: 1 to 64 letters, digits or underscores",
                    v.name
                ),
            ));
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
            ssl_verify: c.ssl_verify,
            client,
            error_condition,
            ignore_timeouts: c.ignore_timeouts,
            variables: c.variables,
            event_url: safe_url(&c.uri),
            phase,
            max_body_size,
            reads_request_body,
            reads_response_body,
            uri: c.uri,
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

    /// Cache the request as built, after HTTP header replacement. Keep the
    /// order of values for each field, but ignore the order of field names.
    fn cache_key(&self, route: &str, request: &reqwest::Request) -> Option<[u8; 32]> {
        if self.cache_ttl.is_zero() {
            return None;
        }
        let mut sorted: Vec<_> = request
            .headers()
            .iter()
            .map(|(k, v)| (k.as_str(), v.as_bytes()))
            .collect();
        sorted.sort_by_key(|&(name, _)| name);
        let mut h = openssl::sha::Sha256::new();
        let mut part = |b: &[u8]| {
            h.update(&(b.len() as u64).to_be_bytes());
            h.update(b);
        };
        part(route.as_bytes());
        // A configuration reload can change these without changing the URL.
        part(&self.cache_ttl.as_secs().to_be_bytes());
        part(&[u8::from(self.ssl_verify)]);
        part(request.method().as_str().as_bytes());
        part(request.url().as_str().as_bytes());
        part(&(sorted.len() as u64).to_be_bytes());
        for (name, value) in sorted {
            part(name.as_bytes());
            part(value);
        }
        match request.body() {
            Some(body) => {
                part(b"1");
                part(body.as_bytes()?);
            }
            None => part(b"0"),
        }
        Some(h.finish())
    }

    /// The service's answer (and whether it came from the cache), or why
    /// there is none.
    async fn call(
        &self,
        req: &RequestInfo<'_>,
        ctx: &PluginCtx,
        scope: Scope<'_>,
    ) -> Result<(Arc<Answer>, bool), Failure> {
        let uri = fill(&self.uri, req, ctx, scope);
        if private_target(&uri) {
            log::error!("{NAME}: SSRF blocked - callout to a private IP: {uri}");
            return Err("Callout to private IP addresses is not allowed"
                .to_string()
                .into());
        }
        let headers: Vec<(String, String)> = self
            .headers
            .iter()
            .map(|(k, v)| (k.clone(), fill(v, req, ctx, scope)))
            .collect();
        let body = self.body.as_deref().map(|b| fill(b, req, ctx, scope));
        let request = self.request(&uri, &headers, body).build()?;
        let key = self.cache_key(req.route_id, &request);
        if let Some(key) = key {
            let cache = CACHE.lock().unwrap();
            if let Some((answer, until)) = cache.get(&key) {
                if *until > Instant::now() {
                    return Ok((answer.clone(), true));
                }
            }
        }
        let res = self.client.execute(request).await?;
        let status = res.status().as_u16();
        let headers = res
            .headers()
            .iter()
            .filter_map(|(k, v)| Some((k.as_str().to_string(), v.to_str().ok()?.to_string())))
            .collect();
        let body = res.text().await?;
        if status >= 400 {
            log::warn!("{NAME}: external call to {uri} returned {status}");
        }
        let answer = Arc::new(Answer {
            status,
            headers,
            body,
        });
        if let Some(key) = key.filter(|_| (200..300).contains(&status)) {
            let mut cache = CACHE.lock().unwrap();
            if cache.len() >= CACHE_SIZE {
                let now = Instant::now();
                cache.retain(|_, (_, until)| *until > now);
                if cache.len() >= CACHE_SIZE {
                    // the entry closest to expiry makes room
                    if let Some(k) = cache.iter().min_by_key(|(_, (_, u))| *u).map(|(k, _)| *k) {
                        cache.remove(&k);
                    }
                }
            }
            cache.insert(key, (answer.clone(), Instant::now() + self.cache_ttl));
        }
        Ok((answer, false))
    }

    /// Counts, logs and keeps an event of this request.
    fn emit(&self, req: &RequestInfo, ctx: &mut PluginCtx, ev: CalloutEvent) {
        if ev.event != "dispatched" {
            count(req.route_id, &ev);
        }
        log_event(req, ctx.consumer_name(), &ev);
        if ctx.callouts.len() < EVENTS_KEPT {
            ctx.callouts.push(ev);
        }
    }

    fn exit(&self) -> Outcome {
        Outcome::Reply(Reply::message(self.error_status, &self.error_message))
    }

    /// Sends the call in the background; the request goes on.
    fn dispatch(&self, req: &RequestInfo, ctx: &mut PluginCtx, scope: Scope<'_>, started: Instant) {
        let uri = fill(&self.uri, req, ctx, scope);
        if private_target(&uri) {
            log::error!("{NAME}: SSRF blocked (fire-and-forget) - {uri}");
            let f = Failure::from("Callout to private IP addresses is not allowed".to_string());
            let mut ev = CalloutEvent::failure("failed_ignored", &self.event_url, started, &f);
            ev.swallowed_by = Some("fire_and_forget");
            self.emit(req, ctx, ev);
            return;
        }
        let headers: Vec<(String, String)> = match scope {
            // the Lua plugin sends these headers without substitution
            Scope::Request => self.headers.clone(),
            _ => self
                .headers
                .iter()
                .map(|(k, v)| (k.clone(), fill(v, req, ctx, scope)))
                .collect(),
        };
        let body = self.body.as_deref().map(|b| fill(b, req, ctx, scope));
        let call = self.request(&uri, &headers, body);
        let line = EventLine::of(req, ctx.consumer_name());
        let url = self.event_url.clone();
        tokio::spawn(async move {
            let ev = match call.send().await {
                Ok(res) => CalloutEvent {
                    status: Some(res.status().as_u16()),
                    ..CalloutEvent::new("ok", &url, started)
                },
                Err(e) => {
                    let mut ev = CalloutEvent::failure("failed", &url, started, &e.into());
                    ev.swallowed_by = Some("fire_and_forget");
                    ev
                }
            };
            count(&line.route_id, &ev);
            line.log(&ev);
        });
        self.emit(
            req,
            ctx,
            CalloutEvent::new("dispatched", &self.event_url, started),
        );
    }

    /// Calls the service and judges its answer: `None` when the request is
    /// to be refused, else the answer it goes on with (none when there was
    /// no answer, or the call went to the background).
    async fn exchange(
        &self,
        req: &RequestInfo<'_>,
        ctx: &mut PluginCtx,
        scope: Scope<'_>,
    ) -> Option<Option<Arc<Answer>>> {
        let started = Instant::now();
        if self.fire_and_forget {
            self.dispatch(req, ctx, scope, started);
            return Some(None);
        }
        let status_mode = !self.exit_on_status.is_empty();
        let (answer, cached) = match self.call(req, ctx, scope).await {
            Ok(a) => a,
            Err(f) => {
                let swallowed_by = if status_mode {
                    Some("exit_on_status")
                } else if !self.exit_on_error {
                    Some("exit_on_error")
                } else if self.ignore_timeouts && f.timeout {
                    Some("ignore_timeouts")
                } else {
                    None
                };
                let event = if swallowed_by.is_some() {
                    "failed_ignored"
                } else {
                    "failed"
                };
                let mut ev = CalloutEvent::failure(event, &self.event_url, started, &f);
                ev.swallowed_by = swallowed_by;
                self.emit(req, ctx, ev);
                if swallowed_by.is_some() {
                    log::warn!("{NAME}: continuing despite error: {}", f.error);
                    return Some(None);
                }
                return None;
            }
        };
        let reject = if status_mode {
            self.exit_on_status.contains(&answer.status)
        } else if !self.exit_on_error {
            false
        } else if let Some(cond) = &self.error_condition {
            let json: OnceCell<Option<Value>> = OnceCell::new();
            let decoded = || {
                json.get_or_init(|| serde_json::from_str::<Value>(&answer.body).ok())
                    .as_ref()
            };
            cond.eval_lists(
                &|name| answer_var(name, &answer, decoded(), req, ctx, scope),
                &|name| crate::vars::list(name, req, ctx),
            )
        } else {
            answer.status >= 400
        };
        let mut ev = CalloutEvent::new(
            if reject { "rejected" } else { "ok" },
            &self.event_url,
            started,
        );
        ev.status = Some(answer.status);
        ev.cached = cached;
        if reject {
            ev.rejected_with = Some(self.error_status);
            ev.body = Some(event_body(&answer.body));
        }
        self.emit(req, ctx, ev);
        (!reject).then_some(Some(answer))
    }

    /// Keeps the answer's `variables` in `ctx` and returns the `extract`
    /// headers to set.
    fn take_fields(&self, answer: &Answer, ctx: &mut PluginCtx) -> Vec<(String, String)> {
        if self.extract.is_empty() && self.variables.is_empty() {
            return vec![];
        }
        let Ok(decoded) = serde_json::from_str::<Value>(&answer.body) else {
            log::warn!("{NAME}: failed to decode callout response as JSON");
            return vec![];
        };
        if decoded == Value::Bool(false) {
            // cjson's false is not a decoded document for the Lua plugin
            return vec![];
        }
        for var in &self.variables {
            ctx.vars.retain(|(k, _)| *k != var.name);
            if let Some(v) = jsonpath(&decoded, &var.source).filter(|v| !v.is_null()) {
                ctx.vars.push((var.name.clone(), lua_tostring(v)));
            }
        }
        self.extract
            .iter()
            .filter_map(|rule| {
                jsonpath(&decoded, &rule.source)
                    .map(|v| (rule.target_header.clone(), lua_tostring(v)))
            })
            .collect()
    }

    /// The request phase.
    async fn run(&self, req: &RequestInfo<'_>, ctx: &mut PluginCtx) -> Outcome {
        match self.phase {
            Phase::Request => {}
            Phase::Response => return Outcome::Continue,
            Phase::Log => {
                // the copies of the bodies the call sends
                if self.reads_request_body {
                    ctx.capture_request_body = ctx.capture_request_body.max(self.max_body_size);
                }
                if self.reads_response_body {
                    ctx.capture_response_body = ctx.capture_response_body.max(self.max_body_size);
                }
                return Outcome::Continue;
            }
        }
        match self.exchange(req, ctx, Scope::Request).await {
            None => self.exit(),
            Some(None) => Outcome::Continue,
            Some(Some(answer)) => {
                for (k, v) in self.take_fields(&answer, ctx) {
                    ctx.set_request_header(&k, &[v]);
                }
                Outcome::Continue
            }
        }
    }

    /// The response header phase: once the upstream (or a plugin) answered.
    async fn respond(
        &self,
        req: &RequestInfo<'_>,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) -> Option<usize> {
        if self.phase != Phase::Response || ctx.callout_reply.is_some() {
            // a callout before this one already refused the answer
            return None;
        }
        match self.exchange(req, ctx, Scope::Response(resp)).await {
            None => {
                let reply = Reply::message(self.error_status, &self.error_message);
                let _ = resp.set_status(reply.status);
                for h in [
                    "content-length",
                    "content-encoding",
                    "content-range",
                    "etag",
                    "last-modified",
                ] {
                    resp.remove_header(h);
                }
                for (k, v) in reply.headers {
                    let _ = resp.insert_header(k, v);
                }
                ctx.callout_reply = Some(reply.body);
                // the body filter puts the refusal in the answer's place
                Some(0)
            }
            Some(None) => None,
            Some(Some(answer)) => {
                for (k, v) in self.take_fields(&answer, ctx) {
                    if resp.insert_header(k.clone(), v.as_str()).is_err() {
                        log::warn!("{NAME}: header {k} is not valid: not set");
                    }
                }
                None
            }
        }
    }
}

/// Where the variables of a callout's templates and condition come from.
#[derive(Clone, Copy)]
enum Scope<'r> {
    Request,
    /// The answer sent downstream, its status and headers (`$status`,
    /// `$upstream_http_<h>`, `$sent_http_<h>`).
    Response(&'r ResponseHeader),
    /// After the response: the log phase's variables, and the bodies
    /// (`$request_body`, `$response_body`) the proxy kept.
    Log,
}

fn var(name: &str, req: &RequestInfo, ctx: &PluginCtx, scope: Scope) -> Option<String> {
    match scope {
        Scope::Request => crate::vars::get(name, req, ctx).map(|v| v.into_owned()),
        Scope::Response(resp) => crate::vars::get_response(name, req, ctx, resp),
        Scope::Log => match name {
            "response_body" => crate::plugins::observability::logger::captured_response(ctx),
            "request_body" => Some(
                String::from_utf8_lossy(match &ctx.request_body {
                    Some(b) => &b.data[..],
                    None => &ctx.captured_request_body[..],
                })
                .into_owned(),
            ),
            _ => crate::plugins::observability::var_text(name, req, ctx),
        },
    }
}

/// `$name` replaced by the variable of `scope` (empty when unset).
fn fill(s: &str, req: &RequestInfo, ctx: &PluginCtx, scope: Scope) -> String {
    super::substitute_with(s, &|name| var(name, req, ctx, scope))
}

/// The variables an `error_condition` reads: `callout_status`,
/// `callout_body`, `callout_http_<header>`, a JSONPath (`$.a.b`) of the
/// JSON answer, else the variables of the phase.
fn answer_var(
    name: &str,
    answer: &Answer,
    json: Option<&Value>,
    req: &RequestInfo,
    ctx: &PluginCtx,
    scope: Scope,
) -> Option<String> {
    if name.starts_with('$') {
        return jsonpath(json?, name)
            .filter(|v| !v.is_null())
            .map(lua_tostring);
    }
    if let Some(h) = name.strip_prefix("callout_http_") {
        let h = h.replace('_', "-");
        return answer
            .headers
            .iter()
            .find(|(k, _)| k.eq_ignore_ascii_case(&h))
            .map(|(_, v)| v.clone());
    }
    match name {
        "callout_status" => Some(answer.status.to_string()),
        "callout_body" => Some(answer.body.clone()),
        _ => var(name, req, ctx, scope),
    }
}

fn count(route: &str, ev: &CalloutEvent) {
    let m = crate::metrics::metrics();
    m.callouts.with_label_values(&[route, ev.event]).inc();
    m.callout_seconds
        .with_label_values(&[route])
        .observe(ev.duration_ms / 1e3);
}

/// What a log line says of the request, kept for calls that end after it.
struct EventLine {
    route_id: String,
    service_id: Option<String>,
    method: String,
    path: String,
    consumer: Option<String>,
}

impl EventLine {
    fn of(req: &RequestInfo, consumer: Option<&str>) -> Self {
        EventLine {
            route_id: req.route_id.to_string(),
            service_id: req.service_id.map(str::to_string),
            method: req.method.to_string(),
            path: req.path.to_string(),
            consumer: consumer.map(str::to_string),
        }
    }

    /// One JSON line on the `fuseone_gw::callout` target: `ok` and
    /// `dispatched` at debug, `rejected` at info (why a client was denied
    /// is asked of the gateway), failures at warn (a failure let through
    /// most of all: the request passed as if approved).
    fn log(&self, ev: &CalloutEvent) {
        let level = level(ev);
        if !log::log_enabled!(target: "fuseone_gw::callout", level) {
            return;
        }
        let mut line = serde_json::json!({
            "route_id": self.route_id,
            "service_id": self.service_id,
            "method": self.method,
            "path": self.path,
            "consumer": self.consumer,
        });
        if let (Some(m), Ok(Value::Object(e))) = (line.as_object_mut(), serde_json::to_value(ev)) {
            m.extend(e);
        }
        log::log!(target: "fuseone_gw::callout", level, "{line}");
    }
}

fn log_event(req: &RequestInfo, consumer: Option<&str>, ev: &CalloutEvent) {
    if log::log_enabled!(target: "fuseone_gw::callout", level(ev)) {
        EventLine::of(req, consumer).log(ev);
    }
}

fn level(ev: &CalloutEvent) -> log::Level {
    match ev.event {
        "ok" | "dispatched" => log::Level::Debug,
        "rejected" => log::Level::Info,
        _ => log::Level::Warn,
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
    fn request_body_limit(&self) -> Option<usize> {
        (self.phase == Phase::Request && self.reads_request_body).then_some(self.max_body_size)
    }
    fn on_response(&self) -> bool {
        self.phase != Phase::Request
    }
    fn is_response_io(&self) -> bool {
        self.phase == Phase::Response
    }
    fn header_filter_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        resp: &'a mut ResponseHeader,
        ctx: &'a mut PluginCtx,
    ) -> ResponseFuture<'a> {
        Box::pin(self.respond(req, resp, ctx))
    }
    fn body_filter(&self, body: &mut Vec<u8>, ctx: &mut PluginCtx) {
        if let Some(refusal) = ctx.callout_reply.take() {
            *body = refusal.into_bytes();
        }
    }
    fn log(&self, req: &RequestInfo, ctx: &mut PluginCtx) {
        if self.phase == Phase::Log {
            self.dispatch(req, ctx, Scope::Log, Instant::now());
        }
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
            if path == "/slow" {
                std::thread::sleep(Duration::from_millis(400));
                return http_response(200, &[], "{}");
            }
            if path.starts_with("/decision") {
                return http_response(
                    200,
                    &[("x-risk", "high")],
                    "  {\"decision\":   \"deny\",\n  \"code\": \"0014\", \"score\": 0.93}",
                );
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

    fn base(addr: &str) -> String {
        format!("http://localhost:{}", addr.rsplit(':').next().unwrap())
    }

    fn events(ctx: &PluginCtx) -> Vec<Value> {
        ctx.callouts
            .iter()
            .map(|e| serde_json::to_value(e).unwrap())
            .collect()
    }

    fn replied(out: &Outcome) -> Option<u16> {
        match out {
            Outcome::Reply(r) => Some(r.status),
            Outcome::Continue => None,
        }
    }

    #[test]
    fn an_error_condition_decides_on_the_answer() {
        let (addr, _) = service();
        let conf = |cond: Value| {
            json!({"uri": format!("{}/decision", base(&addr)), "exit_on_error": true,
                "error_status": 403, "error_condition": cond})
        };
        // the JSON document, the answer's headers and status, and the request
        for cond in [
            json!([["$.decision", "==", "deny"]]),
            json!([["$.score", ">", 0.9]]),
            json!([["callout_http_x_risk", "==", "high"]]),
            json!([["callout_status", "==", 200], ["http_x_t", "==", "acme"]]),
            json!([["callout_body", "~~", "0014"]]),
        ] {
            let (out, _) = run(conf(cond.clone()), Req::get("/").header("x-t", "acme"));
            assert_eq!(replied(&out), Some(403), "{cond}");
        }
        for cond in [
            json!([["$.decision", "==", "allow"]]),
            json!([["$.nope", "==", "x"]]),
            json!([["callout_status", ">=", 400]]),
        ] {
            let (out, _) = run(conf(cond.clone()), Req::get("/"));
            assert_eq!(replied(&out), None, "{cond}");
        }
        // without exit_on_error the condition is not looked at
        let mut c = conf(json!([["$.decision", "==", "deny"]]));
        c["exit_on_error"] = json!(false);
        assert_eq!(replied(&run(c, Req::get("/")).0), None);
    }

    #[test]
    fn a_rejection_keeps_why() {
        let (addr, _) = service();
        let (out, ctx) = run(
            json!({"uri": format!("{}/decision?secret=s3", base(&addr)), "exit_on_error": true,
                "error_status": 403, "error_condition": [["$.decision", "==", "deny"]]}),
            Req::get("/"),
        );
        assert_eq!(replied(&out), Some(403));
        let ev = events(&ctx);
        assert_eq!(ev.len(), 1);
        let e = &ev[0];
        assert_eq!(e["event"], "rejected");
        assert_eq!(e["status"], 200);
        assert_eq!(e["rejected_with"], 403);
        // the body, its spaces collapsed; the URL without its query
        assert_eq!(
            e["body"],
            r#"{"decision": "deny", "code": "0014", "score": 0.93}"#
        );
        assert_eq!(e["url"], format!("{}/decision?<omitted>", base(&addr)));
        assert!(e["duration_ms"].as_f64().unwrap() >= 0.0);
    }

    #[test]
    fn variables_are_kept_for_the_plugins_after() {
        let (addr, _) = service();
        let (out, ctx) = run(
            json!({"uri": format!("{}/decision", base(&addr)),
                "variables": [{"name": "risk_code", "source": "$.code"},
                    {"name": "risk_score", "source": "$.score"},
                    {"name": "none", "source": "$.nope"}]}),
            Req::get("/"),
        );
        assert_eq!(out, Outcome::Continue);
        let req = Req::get("/");
        let get = |n: &str| crate::vars::get(n, &req.info(), &ctx).map(|v| v.into_owned());
        assert_eq!(get("ctx_risk_code").as_deref(), Some("0014"));
        assert_eq!(get("ctx_risk_score").as_deref(), Some("0.93"));
        assert_eq!(get("ctx_none"), None);
        assert_eq!(events(&ctx)[0]["event"], "ok");
    }

    #[test]
    fn timeout_sets_the_timeouts_not_given() {
        let (addr, _) = service();
        let slow = |extra: Value| {
            let mut c = json!({"uri": format!("{}/slow", base(&addr)), "exit_on_error": true});
            c.as_object_mut()
                .unwrap()
                .extend(extra.as_object().unwrap().clone());
            c
        };
        // the service answers in 400 ms: past a 100 ms timeout
        let (out, ctx) = run(slow(json!({"timeout": 100})), Req::get("/"));
        assert_eq!(replied(&out), Some(503));
        assert_eq!(events(&ctx)[0]["timeout"], true);
        // a timeout given on its own wins over the common one
        let (out, ctx) = run(
            slow(json!({"timeout": 100, "read_timeout": 2000})),
            Req::get("/"),
        );
        assert_eq!(replied(&out), None);
        assert_eq!(events(&ctx)[0]["event"], "ok");
        // above a timeout's own maximum, that maximum is used
        assert!(HttpCallout::from_conf(&slow(json!({"timeout": 60000}))).is_ok());
        assert!(HttpCallout::from_conf(&slow(json!({"timeout": 60001}))).is_err());
    }

    #[test]
    fn timeouts_can_be_let_through() {
        let (addr, _) = service();
        let slow = |ignore: bool| {
            json!({"uri": format!("{}/slow", base(&addr)), "exit_on_error": true,
                "read_timeout": 100, "ignore_timeouts": ignore})
        };
        let (out, ctx) = run(slow(true), Req::get("/"));
        assert_eq!(replied(&out), None);
        let e = &events(&ctx)[0];
        assert_eq!(e["event"], "failed_ignored");
        assert_eq!(e["timeout"], true);
        assert_eq!(e["swallowed_by"], "ignore_timeouts");

        let (out, ctx) = run(slow(false), Req::get("/"));
        assert_eq!(replied(&out), Some(503));
        let e = &events(&ctx)[0];
        assert_eq!(e["event"], "failed");
        assert_eq!(e["timeout"], true);

        // a refused connection is not a timeout
        let (out, ctx) = run(
            json!({"uri": "http://localhost:1/x", "exit_on_error": true, "ignore_timeouts": true}),
            Req::get("/"),
        );
        assert_eq!(replied(&out), Some(503));
        let e = &events(&ctx)[0];
        assert_eq!(e["event"], "failed");
        assert!(e.get("timeout").is_none(), "{e}");
        assert!(e["error"].as_str().is_some_and(|m| !m.is_empty()));
    }

    #[test]
    fn failures_let_through_say_which_rule_did() {
        let (addr, _) = service();
        let down = "http://localhost:1/x";
        let (_, ctx) = run(json!({"uri": down}), Req::get("/"));
        assert_eq!(events(&ctx)[0]["event"], "failed_ignored");
        // the error does not repeat the URL called, which may hold secrets
        let (_, ctx) = run(
            json!({"uri": "http://localhost:1/x?key=$arg_k"}),
            Req::get("/?k=s3cret"),
        );
        let error = events(&ctx)[0]["error"].as_str().unwrap().to_string();
        assert!(!error.contains("s3cret") && !error.is_empty(), "{error}");
        assert_eq!(events(&ctx)[0]["swallowed_by"], "exit_on_error");
        let (_, ctx) = run(json!({"uri": down, "exit_on_status": [401]}), Req::get("/"));
        assert_eq!(events(&ctx)[0]["swallowed_by"], "exit_on_status");
        // an answer the rules let through is an ok, with its status
        let (_, ctx) = run(
            json!({"uri": format!("{}/status/500", base(&addr))}),
            Req::get("/"),
        );
        assert_eq!(events(&ctx)[0]["event"], "ok");
        assert_eq!(events(&ctx)[0]["status"], 500);
        // the SSRF check
        let (_, ctx) = run(
            json!({"uri": "http://10.0.0.1/x", "exit_on_error": true}),
            Req::get("/"),
        );
        assert_eq!(events(&ctx)[0]["event"], "failed");
    }

    #[test]
    fn cached_and_background_calls_leave_events_too() {
        let (addr, _) = service();
        let conf = json!({"uri": format!("{}/cached-ev", base(&addr)), "cache_ttl": 60});
        run(conf.clone(), Req::get("/"));
        let (_, ctx) = run(conf, Req::get("/"));
        assert_eq!(events(&ctx)[0]["cached"], true);
        let (_, ctx) = run(
            json!({"uri": format!("{}/ff", base(&addr)), "fire_and_forget": true}),
            Req::get("/"),
        );
        assert_eq!(events(&ctx)[0]["event"], "dispatched");
        assert!(events(&ctx)[0].get("status").is_none());
    }

    #[test]
    fn calls_are_counted_by_route_and_outcome() {
        let (addr, _) = service();
        let count = |outcome: &str| {
            crate::metrics::metrics()
                .callouts
                .with_label_values(&["callout-metrics", outcome])
                .get()
        };
        let before = (count("ok"), count("rejected"));
        let mut req = Req::get("/");
        req.route_id = "callout-metrics".into();
        let p = |c: Value| HttpCallout::from_conf(&c).unwrap();
        let go = |plugin: HttpCallout| {
            let mut ctx = PluginCtx::default();
            block_on(plugin.access_io(&req.info(), &mut ctx, &Consumers::default()));
        };
        go(p(json!({"uri": format!("{}/decision", base(&addr))})));
        go(p(
            json!({"uri": format!("{}/decision", base(&addr)), "exit_on_error": true,
            "error_condition": [["$.decision", "==", "deny"]]}),
        ));
        assert_eq!(
            (count("ok"), count("rejected")),
            (before.0 + 1, before.1 + 1)
        );
    }

    #[test]
    fn bodies_and_urls_as_events_keep_them() {
        assert_eq!(event_body("   "), "");
        assert_eq!(event_body("  a \n\t b  "), "a b");
        let long = format!("{}{}", " ".repeat(2000), "x".repeat(300));
        let cut = event_body(&long);
        assert_eq!(cut, format!("{}...[truncated]", "x".repeat(256)));
        // multibyte characters are counted, not split
        assert_eq!(event_body(&"é".repeat(300)).chars().count(), 256 + 14);
        assert_eq!(
            safe_url("https://u:p@h:1/a/b?k=v#f"),
            "https://<omitted>@h:1/a/b?<omitted>"
        );
        assert_eq!(safe_url("http://h/$uri"), "http://h/$uri");
        assert_eq!(safe_url("http://h#x"), "http://h");
    }

    /// Runs a callout's request phase, then its response header phase on a
    /// 200 the upstream answered with an `x-order` header.
    fn respond(conf: Value) -> (HttpCallout, Option<usize>, ResponseHeader, PluginCtx) {
        let p = HttpCallout::from_conf(&conf).unwrap();
        let mut ctx = PluginCtx {
            upstream_status: Some(200),
            ..Default::default()
        };
        let mut resp = ResponseHeader::build(200, None).unwrap();
        for (k, v) in [
            ("x-order", "o-7"),
            ("content-length", "8"),
            ("content-encoding", "gzip"),
        ] {
            resp.insert_header(k, v).unwrap();
        }
        let req = Req::get("/pay");
        let out = block_on(p.access_io(&req.info(), &mut ctx, &Consumers::default()));
        assert_eq!(out, Outcome::Continue);
        let limit = block_on(p.header_filter_io(&req.info(), &mut resp, &mut ctx));
        (p, limit, resp, ctx)
    }

    #[test]
    fn the_response_phase_calls_with_the_answer_and_can_refuse_it() {
        let (addr, seen) = service();
        let (p, limit, resp, mut ctx) = respond(json!({"phase": "response",
            "uri": format!("{}/decision?order=$upstream_http_x_order&status=$status", base(&addr)),
            "exit_on_error": true, "error_status": 502, "error_message": "refused",
            "error_condition": [["status", "==", 200], ["$.decision", "==", "deny"]]}));
        // called once, after the upstream answered, with what it answered
        let raw = seen.lock().unwrap().clone();
        assert_eq!(raw.len(), 1);
        assert!(
            raw[0].starts_with("GET /decision?order=o-7&status=200 "),
            "{}",
            raw[0]
        );
        // the answer is replaced by the refusal
        assert_eq!(resp.status.as_u16(), 502);
        assert_eq!(resp.headers["content-type"], "application/json");
        assert!(resp.headers.get("content-length").is_none());
        assert!(resp.headers.get("content-encoding").is_none());
        let mut body = b"upstream".to_vec();
        body.truncate(limit.expect("the body is replaced"));
        p.body_filter(&mut body, &mut ctx);
        assert_eq!(body, b"{\"message\":\"refused\"}\n");
        assert_eq!(events(&ctx)[0]["event"], "rejected");
        assert_eq!(events(&ctx)[0]["rejected_with"], 502);
    }

    #[test]
    fn the_response_phase_sets_response_headers_and_variables() {
        let (addr, _) = service();
        let (_, limit, resp, ctx) = respond(json!({"phase": "response",
            "uri": format!("{}/decision", base(&addr)),
            "exit_on_error": true, "error_condition": [["status", ">=", 500]],
            "extract": [{"source": "$.code", "target_header": "X-Risk-Code"}],
            "variables": [{"name": "decision", "source": "$.decision"}]}));
        assert_eq!(resp.status.as_u16(), 200);
        assert_eq!(limit, None, "the body is left alone");
        assert_eq!(resp.headers["x-risk-code"], "0014");
        assert_eq!(resp.headers["content-length"], "8");
        let req = Req::get("/");
        assert_eq!(
            crate::vars::get("ctx_decision", &req.info(), &ctx).as_deref(),
            Some("deny")
        );
        assert_eq!(events(&ctx)[0]["event"], "ok");
    }

    #[test]
    fn request_bodies_can_be_sent() {
        let (addr, seen) = service();
        let conf = |extra: Value| {
            let mut c = json!({"uri": format!("{}/body", base(&addr)), "method": "POST",
                "body": "{\"payload\": $request_body}"});
            c.as_object_mut()
                .unwrap()
                .extend(extra.as_object().unwrap().clone());
            HttpCallout::from_conf(&c).unwrap()
        };
        assert_eq!(conf(json!({})).request_body_limit(), Some(65_536));
        assert_eq!(
            conf(json!({"max_body_size": 10})).request_body_limit(),
            Some(10)
        );
        let plain = HttpCallout::from_conf(&json!({"uri": "http://x", "body": "{}"})).unwrap();
        assert_eq!(plain.request_body_limit(), None);
        let mut ctx = PluginCtx {
            request_body: Some(crate::plugins::RequestBody {
                data: bytes::Bytes::from_static(br#"{"amount": 10}"#),
                complete: true,
                declared: Some(14),
            }),
            ..Default::default()
        };
        let p = conf(json!({}));
        block_on(p.access_io(&Req::get("/").info(), &mut ctx, &Consumers::default()));
        let raw = seen.lock().unwrap()[0].clone();
        assert!(raw.ends_with(r#"{"payload": {"amount": 10}}"#), "{raw}");
        // a request phase callout does not call again on the response
        let mut resp = ResponseHeader::build(200, None).unwrap();
        let limit = block_on(p.header_filter_io(&Req::get("/").info(), &mut resp, &mut ctx));
        assert_eq!((limit, seen.lock().unwrap().len()), (None, 1));
    }

    #[test]
    fn the_log_phase_sends_the_response_after_it() {
        let (addr, seen) = service();
        let p = HttpCallout::from_conf(&json!({"phase": "log",
            "uri": format!("{}/audit$uri", base(&addr)), "method": "POST",
            "body": "{\"response\": $response_body}"}))
        .unwrap();
        assert!(p.on_response());
        // bodies sent after the response are copies, not read before the
        // plugins
        let after = HttpCallout::from_conf(&json!({"phase": "log", "uri": "http://x",
            "body": "$request_body"}))
        .unwrap();
        assert_eq!(after.request_body_limit(), None);
        let req = Req::get("/pay");
        let mut ctx = PluginCtx::default();
        block_on(async {
            // asks for a copy of the response body
            p.access_io(&req.info(), &mut ctx, &Consumers::default())
                .await;
            assert_eq!(ctx.capture_response_body, 65_536);
            assert!(seen.lock().unwrap().is_empty(), "not called before");
            ctx.captured_response_body = br#"{"paid": true}"#.to_vec();
            p.log(&req.info(), &mut ctx);
            for _ in 0..200 {
                if !seen.lock().unwrap().is_empty() {
                    break;
                }
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
        });
        let raw = seen.lock().unwrap()[0].clone();
        assert!(raw.starts_with("POST /audit/pay "), "{raw}");
        assert!(raw.ends_with(r#"{"response": {"paid": true}}"#), "{raw}");
        assert_eq!(events(&ctx)[0]["event"], "dispatched");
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
        assert!(bad(
            json!({"uri": "http://x", "error_condition": [["a", "bogus", 1]]})
        ));
        assert!(bad(
            json!({"uri": "http://x", "error_condition": [["a", "==", 1]],
            "exit_on_status": [401]})
        ));
        assert!(bad(
            json!({"uri": "http://x", "variables": [{"name": "a-b", "source": "$.a"}]})
        ));
        assert!(bad(
            json!({"uri": "http://x", "variables": [{"name": "", "source": "$.a"}]})
        ));
        assert!(bad(json!({"uri": "http://x", "phase": "body"})));
        assert!(bad(json!({"uri": "http://x", "max_body_size": 0})));
        // the log phase runs after the response: nothing to refuse or set
        for extra in [
            json!({"exit_on_error": true}),
            json!({"exit_on_status": [401]}),
            json!({"extract": [{"source": "$.a", "target_header": "X-A"}]}),
            json!({"variables": [{"name": "a", "source": "$.a"}]}),
        ] {
            let mut c = json!({"uri": "http://x", "phase": "log"});
            c.as_object_mut()
                .unwrap()
                .extend(extra.as_object().unwrap().clone());
            assert!(bad(c.clone()), "{c}");
        }
        assert!(!bad(
            json!({"uri": "http://x", "phase": "response", "exit_on_error": true})
        ));
        assert!(!bad(
            json!({"uri": "http://x", "exit_on_error": true, "ignore_timeouts": true,
            "error_condition": [["callout_status", ">=", 500]],
            "variables": [{"name": "a_1", "source": "$.a"}]})
        ));
    }

    #[test]
    fn review_cache_isolates_request_variants() {
        let (addr, seen) = http_server(|raw| {
            let variant = if raw.to_lowercase().contains("x-variant: blue") {
                "blue"
            } else {
                "red"
            };
            http_response(200, &[], &json!({"variant": variant}).to_string())
        });
        let conf = json!({"uri": format!("{}/palette", base(&addr)), "cache_ttl":60,
            "headers":{"X-Variant":"$http_x_variant"}, "extract":[{"source":"$.variant","target_header":"X-Palette"}]});
        let (_, first) = run(conf.clone(), Req::get("/").header("x-variant", "blue"));
        let (_, second) = run(conf, Req::get("/").header("x-variant", "red"));
        assert_eq!(header(&first, "X-Palette").as_deref(), Some("blue"));
        let count = seen.lock().unwrap().len();
        assert_eq!(
            header(&second, "X-Palette").as_deref(),
            Some("red"),
            "calls to local stub: {count}"
        );
    }

    #[test]
    fn cache_is_per_route() {
        let (addr, seen) = http_server(|raw| {
            let n = raw.len() % 7;
            http_response(200, &[], &json!({"n": n}).to_string())
        });
        let conf = json!({"uri": format!("{}/route-scope", base(&addr)), "cache_ttl": 60,
            "extract": [{"source": "$.n", "target_header": "X-N"}]});
        let mut one = Req::get("/");
        one.route_id = "route-one".into();
        let mut two = Req::get("/");
        two.route_id = "route-two".into();
        run(conf.clone(), one);
        run(conf, two);
        assert_eq!(
            seen.lock().unwrap().len(),
            2,
            "each route calls the service itself"
        );
    }

    #[test]
    fn cache_answers_an_equivalent_call() {
        let (addr, seen) = http_server(|_| http_response(200, &[], r#"{"tier":"gold"}"#));
        let conf = json!({"uri": format!("{}/same", base(&addr)), "cache_ttl": 60,
            "method": "POST", "body": "{\"id\":\"$http_x_id\"}",
            "headers": {"X-Token": "$http_x_token"},
            "extract": [{"source": "$.tier", "target_header": "X-Tier"}]});
        let call = || Req::get("/").header("x-token", "t-1").header("x-id", "7");
        let (_, first) = run(conf.clone(), call());
        let (_, second) = run(conf.clone(), call());
        assert_eq!(header(&first, "X-Tier").as_deref(), Some("gold"));
        assert_eq!(header(&second, "X-Tier").as_deref(), Some("gold"));
        assert_eq!(seen.lock().unwrap().len(), 1, "the second call is a hit");
        // another body is another call
        run(
            conf,
            Req::get("/").header("x-token", "t-1").header("x-id", "8"),
        );
        assert_eq!(seen.lock().unwrap().len(), 2);
    }

    #[test]
    fn cache_uses_the_effective_header_value() {
        // A legacy configuration may name the same HTTP field twice with
        // different spelling. Compare each cached result with the service.
        let (addr, _) = http_server(|raw| {
            let text = raw.to_ascii_lowercase();
            let palette = text
                .lines()
                .find_map(|line| line.strip_prefix("x-palette: "))
                .unwrap_or("missing");
            http_response(200, &[], &json!({"palette": palette}).to_string())
        });
        let compare = |ttl: u32, a: &str, b: &str| {
            let conf = json!({
                "uri": format!("{}/effective-fields", base(&addr)), "cache_ttl":ttl,
                "headers":{"X-Palette":"$http_x_a", "x-palette":"$http_x_b"},
                "extract":[{"source":"$.palette","target_header":"X-Result"}]
            });
            let (_, ctx) = run(conf, Req::get("/").header("x-a", a).header("x-b", b));
            header(&ctx, "X-Result").unwrap()
        };
        let first = compare(0, "blue", "red");
        let second = compare(0, "red", "blue");
        assert_ne!(first, second);
        assert_eq!(compare(60, "blue", "red"), first);
        assert_eq!(compare(60, "red", "blue"), second);
    }

    #[test]
    fn cache_keeps_equivalent_header_sets() {
        let (addr, seen) = service();
        for headers in [json!({"X-B":"2","X-A":"1"}), json!({"x-a":"1","x-b":"2"})] {
            let conf = json!({"uri":format!("{}/same-fields",base(&addr)),
                "cache_ttl":60, "headers":headers});
            run(conf, Req::get("/"));
        }
        assert_eq!(seen.lock().unwrap().len(), 1);
    }

    #[test]
    fn cache_rechecks_on_verification_change() {
        // A plain loopback stub observes cache isolation across a policy
        // reload. No certificates or external endpoints are involved.
        let (addr, seen) = service();
        for verify in [false, true, true] {
            let conf = json!({"uri":format!("{}/policy",base(&addr)),
                "cache_ttl":60, "ssl_verify":verify});
            run(conf, Req::get("/"));
        }
        assert_eq!(seen.lock().unwrap().len(), 2);
    }

    #[test]
    fn cache_rechecks_on_ttl_change() {
        let (addr, seen) = service();
        for ttl in [600, 5, 5] {
            let conf = json!({"uri":format!("{}/expiry",base(&addr)), "cache_ttl":ttl});
            run(conf, Req::get("/"));
        }
        assert_eq!(seen.lock().unwrap().len(), 2);
    }
}
