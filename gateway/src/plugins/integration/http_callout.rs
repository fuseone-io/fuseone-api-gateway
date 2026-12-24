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
//! `fire_and_forget` sends the call in the background. As in the Lua
//! plugin, a URL whose host holds a private IPv4 address is refused (a
//! network error); host names are not resolved for that check.
//!
//! Each call leaves an event (see [`CalloutEvent`]): in the request's log
//! store record, as a JSON line on the `fuseone_gw::callout` log target,
//! and in `fuseone_gw_callout_total{route,outcome}`.

use super::{jsonpath, lua_tostring, substitute};
use crate::expr::Expr;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use regex::Regex;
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
struct Variable {
    name: String,
    source: String,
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
    error_condition: Option<Value>,
    #[serde(default)]
    ignore_timeouts: bool,
    #[serde(default)]
    variables: Vec<Variable>,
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
    error_condition: Option<Expr>,
    ignore_timeouts: bool,
    variables: Vec<Variable>,
    /// The configured URL as events show it.
    event_url: String,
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
            client,
            error_condition,
            ignore_timeouts: c.ignore_timeouts,
            variables: c.variables,
            event_url: safe_url(&c.uri),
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

    /// The service's answer (and whether it came from the cache), or why
    /// there is none.
    async fn call(
        &self,
        req: &RequestInfo<'_>,
        ctx: &PluginCtx,
    ) -> Result<(Arc<Answer>, bool), Failure> {
        let uri = substitute(&self.uri, req, ctx);
        if private_target(&uri) {
            log::error!("{NAME}: SSRF blocked - callout to a private IP: {uri}");
            return Err("Callout to private IP addresses is not allowed"
                .to_string()
                .into());
        }
        let key = format!("{}:{uri}", self.method);
        let caching = !self.cache_ttl.is_zero();
        if caching {
            let cache = CACHE.lock().unwrap();
            if let Some((answer, until)) = cache.get(&key) {
                if *until > Instant::now() {
                    return Ok((answer.clone(), true));
                }
            }
        }
        let headers: Vec<(String, String)> = self
            .headers
            .iter()
            .map(|(k, v)| (k.clone(), substitute(v, req, ctx)))
            .collect();
        let body = self.body.as_deref().map(|b| substitute(b, req, ctx));
        let res = self.request(&uri, &headers, body).send().await?;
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

    async fn run(&self, req: &RequestInfo<'_>, ctx: &mut PluginCtx) -> Outcome {
        let started = Instant::now();
        if self.fire_and_forget {
            let uri = substitute(&self.uri, req, ctx);
            if private_target(&uri) {
                log::error!("{NAME}: SSRF blocked (fire-and-forget) - {uri}");
                let f = Failure::from("Callout to private IP addresses is not allowed".to_string());
                let mut ev = CalloutEvent::failure("failed_ignored", &self.event_url, started, &f);
                ev.swallowed_by = Some("fire_and_forget");
                self.emit(req, ctx, ev);
                return Outcome::Continue;
            }
            // the Lua plugin sends these headers without substitution
            let call = self.request(
                &uri,
                &self.headers,
                self.body.as_deref().map(|b| substitute(b, req, ctx)),
            );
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
            return Outcome::Continue;
        }
        let status_mode = !self.exit_on_status.is_empty();
        let (answer, cached) = match self.call(req, ctx).await {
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
                    return Outcome::Continue;
                }
                return self.exit();
            }
        };
        let json: OnceCell<Option<Value>> = OnceCell::new();
        let decoded = || {
            json.get_or_init(|| serde_json::from_str::<Value>(&answer.body).ok())
                .as_ref()
        };
        let reject = if status_mode {
            self.exit_on_status.contains(&answer.status)
        } else if !self.exit_on_error {
            false
        } else if let Some(cond) = &self.error_condition {
            cond.eval(&|name| answer_var(name, &answer, decoded(), req, ctx))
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
            self.emit(req, ctx, ev);
            return self.exit();
        }
        self.emit(req, ctx, ev);
        if self.extract.is_empty() && self.variables.is_empty() {
            return Outcome::Continue;
        }
        let Some(decoded) = decoded() else {
            log::warn!("{NAME}: failed to decode callout response as JSON");
            return Outcome::Continue;
        };
        if *decoded == Value::Bool(false) {
            // cjson's false is not a decoded document for the Lua plugin
            return Outcome::Continue;
        }
        for rule in &self.extract {
            if let Some(v) = jsonpath(decoded, &rule.source) {
                ctx.set_request_header(&rule.target_header, &[lua_tostring(v)]);
            }
        }
        for var in &self.variables {
            ctx.vars.retain(|(k, _)| *k != var.name);
            if let Some(v) = jsonpath(decoded, &var.source).filter(|v| !v.is_null()) {
                ctx.vars.push((var.name.clone(), lua_tostring(v)));
            }
        }
        Outcome::Continue
    }
}

/// The variables an `error_condition` reads: `callout_status`,
/// `callout_body`, `callout_http_<header>`, a JSONPath (`$.a.b`) of the
/// JSON answer, else the request's variables.
fn answer_var(
    name: &str,
    answer: &Answer,
    json: Option<&Value>,
    req: &RequestInfo,
    ctx: &PluginCtx,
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
        _ => crate::vars::get(name, req, ctx).map(|v| v.into_owned()),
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
        assert!(!bad(
            json!({"uri": "http://x", "exit_on_error": true, "ignore_timeouts": true,
            "error_condition": [["callout_status", ">=", 500]],
            "variables": [{"name": "a_1", "source": "$.a"}]})
        ));
    }
}
