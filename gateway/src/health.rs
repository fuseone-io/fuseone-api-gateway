// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Health checks of upstream nodes, as APISIX's (lua-resty-healthcheck
//! driven by `apisix/healthcheck_manager.lua`).
//!
//! A [`Checker`] holds the health of each target (a node, at the port the
//! checks probe). Active checks probe the targets in the background: the
//! healthy ones every `active.healthy.interval` seconds, the unhealthy ones
//! every `active.unhealthy.interval`. Passive checks count what real
//! requests got. Counters move a target between four states, as the Lua
//! library does: `healthy` and `mostly_healthy` take traffic, `unhealthy`
//! and `mostly_unhealthy` do not. A success clears the failure counters and
//! a failure clears the success counter; a counter that reaches its limit
//! sets the state.
//!
//! Checkers are kept in a registry by owner (`upstreams/1`, `routes/r`...),
//! so a new configuration revision with the same checks keeps the state of
//! the targets it still has.

use serde_json::Value;
use std::collections::HashMap;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, OnceLock, Weak};
use std::time::{Duration, Instant};

#[derive(Debug, Clone, Copy, PartialEq)]
pub enum Kind {
    Http,
    Https,
    Tcp,
}

/// One side (healthy or unhealthy) of the active or passive settings.
#[derive(Debug, Clone, PartialEq)]
pub struct Side {
    /// Seconds between active checks of the targets in this state; 0: none.
    pub interval: f64,
    pub statuses: Vec<u16>,
    pub successes: u8,
    pub http_failures: u8,
    pub tcp_failures: u8,
    pub timeouts: u8,
}

#[derive(Debug, Clone, PartialEq)]
pub struct Active {
    pub kind: Kind,
    /// Seconds for each socket operation of a probe.
    pub timeout: f64,
    pub concurrency: usize,
    /// Name the probes present (`Host` and SNI fallback).
    pub host: Option<String>,
    /// Port probed instead of the node's.
    pub port: Option<u16>,
    pub method: String,
    pub path: String,
    pub body: String,
    pub verify: bool,
    /// `Name: value` lines sent with each probe.
    pub req_headers: Vec<String>,
    pub healthy: Side,
    pub unhealthy: Side,
}

#[derive(Debug, Clone, PartialEq)]
pub struct Passive {
    pub healthy: Side,
    pub unhealthy: Side,
}

/// An upstream's `checks`, with APISIX's defaults.
#[derive(Debug, Clone, PartialEq)]
pub struct Checks {
    pub active: Active,
    /// Used for failures seen on retries even when not configured (the
    /// library's defaults), as APISIX does.
    pub passive: Passive,
    /// `checks.passive` was configured: final statuses are reported.
    pub passive_configured: bool,
}

const METHODS: &[&str] = &[
    "GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS", "CONNECT", "TRACE", "PURGE",
];

fn err(path: &str, msg: impl std::fmt::Display) -> String {
    format!("checks.{path}: {msg}")
}

fn object<'a>(
    v: &'a Value,
    path: &str,
) -> Result<Option<&'a serde_json::Map<String, Value>>, String> {
    match v {
        Value::Null => Ok(None),
        Value::Object(o) => Ok(Some(o)),
        _ => Err(err(path, "must be an object")),
    }
}

fn int(
    o: &serde_json::Map<String, Value>,
    path: &str,
    key: &str,
    (min, max): (i64, i64),
    default: i64,
) -> Result<i64, String> {
    match o.get(key) {
        None => Ok(default),
        Some(v) => {
            let n = v
                .as_i64()
                .or_else(|| v.as_f64().filter(|f| f.fract() == 0.0).map(|f| f as i64))
                .ok_or_else(|| err(&format!("{path}.{key}"), "must be an integer"))?;
            if n < min || n > max {
                return Err(err(
                    &format!("{path}.{key}"),
                    format!("must be between {min} and {max}"),
                ));
            }
            Ok(n)
        }
    }
}

fn statuses(
    o: &serde_json::Map<String, Value>,
    path: &str,
    default: &[u16],
) -> Result<Vec<u16>, String> {
    let Some(v) = o.get("http_statuses") else {
        return Ok(default.to_vec());
    };
    let path = format!("{path}.http_statuses");
    let items = v.as_array().ok_or_else(|| err(&path, "must be an array"))?;
    if items.is_empty() {
        return Err(err(&path, "must not be empty"));
    }
    let mut out = Vec::new();
    for item in items {
        let n = item
            .as_u64()
            .filter(|n| (200..=599).contains(n))
            .ok_or_else(|| err(&path, "items must be integers from 200 to 599"))?
            as u16;
        if out.contains(&n) {
            return Err(err(&path, "items must be unique"));
        }
        out.push(n);
    }
    Ok(out)
}

fn kind(o: &serde_json::Map<String, Value>, path: &str) -> Result<Kind, String> {
    match o.get("type").map(|v| v.as_str()) {
        None | Some(Some("http")) => Ok(Kind::Http),
        Some(Some("https")) => Ok(Kind::Https),
        Some(Some("tcp")) => Ok(Kind::Tcp),
        _ => Err(err(&format!("{path}.type"), "must be http, https or tcp")),
    }
}

const ACTIVE_HEALTHY: &[u16] = &[200, 302];
const ACTIVE_UNHEALTHY: &[u16] = &[429, 404, 500, 501, 502, 503, 504, 505];
const PASSIVE_HEALTHY: &[u16] = &[
    200, 201, 202, 203, 204, 205, 206, 207, 208, 226, 300, 301, 302, 303, 304, 305, 306, 307, 308,
];
const PASSIVE_UNHEALTHY: &[u16] = &[429, 500, 503];

/// A side of the settings. APISIX's schema gives `interval` a default of 1
/// only inside an object that is there; without the object the library's
/// default, 0, leaves those targets unchecked.
fn side(v: Option<&Value>, path: &str, active: bool, healthy: bool) -> Result<Side, String> {
    let o = match v {
        Some(v) => object(v, path)?,
        None => None,
    };
    let empty = serde_json::Map::new();
    let present = o.is_some();
    let o = o.unwrap_or(&empty);
    let min = if active { 1 } else { 0 };
    let interval = if active {
        int(
            o,
            path,
            "interval",
            (1, i64::MAX),
            if present { 1 } else { 0 },
        )? as f64
    } else {
        0.0
    };
    let (default_statuses, successes, http, tcp, timeouts) = match (active, healthy) {
        (true, true) => (ACTIVE_HEALTHY, 2, 5, 2, 3),
        (true, false) => (ACTIVE_UNHEALTHY, 2, 5, 2, 3),
        (false, true) => (PASSIVE_HEALTHY, 5, 5, 2, 7),
        (false, false) => (PASSIVE_UNHEALTHY, 5, 5, 2, 7),
    };
    Ok(Side {
        interval,
        statuses: statuses(o, path, default_statuses)?,
        successes: int(o, path, "successes", (min, 254), successes)? as u8,
        http_failures: int(o, path, "http_failures", (min, 254), http)? as u8,
        tcp_failures: int(o, path, "tcp_failures", (min, 254), tcp)? as u8,
        timeouts: int(o, path, "timeouts", (min, 254), timeouts)? as u8,
    })
}

impl Checks {
    pub fn parse(v: &Value) -> Result<Checks, String> {
        let o = object(v, "")
            .map_err(|_| "checks: must be an object".to_string())?
            .ok_or("checks: must be an object")?;
        let a = o
            .get("active")
            .ok_or("checks: active is required")
            .and_then(|a| object(a, "active").map_err(|_| "checks.active: must be an object"))?
            .ok_or("checks.active: must be an object")?;
        let text = |key: &str, default: &str| -> Result<String, String> {
            match a.get(key) {
                None => Ok(default.to_string()),
                Some(Value::String(s)) => Ok(s.clone()),
                Some(_) => Err(err(&format!("active.{key}"), "must be a string")),
            }
        };
        let method = text("http_method", "GET")?;
        if !METHODS.contains(&method.as_str()) {
            return Err(err("active.http_method", "is not a valid HTTP method"));
        }
        let timeout = match a.get("timeout") {
            None => 1.0,
            Some(v) => v
                .as_f64()
                .ok_or_else(|| err("active.timeout", "must be a number"))?,
        };
        let req_headers = match a.get("req_headers") {
            None => Vec::new(),
            Some(Value::Array(items)) if !items.is_empty() => items
                .iter()
                .map(|h| {
                    h.as_str()
                        .map(str::to_string)
                        .ok_or_else(|| err("active.req_headers", "items must be strings"))
                })
                .collect::<Result<_, _>>()?,
            Some(_) => return Err(err("active.req_headers", "must be a non-empty array")),
        };
        let host = match a.get("host") {
            None => None,
            Some(Value::String(s)) => Some(s.clone()),
            Some(_) => return Err(err("active.host", "must be a string")),
        };
        let verify = match a.get("https_verify_certificate") {
            None => true,
            Some(Value::Bool(b)) => *b,
            Some(_) => return Err(err("active.https_verify_certificate", "must be a boolean")),
        };
        let active = Active {
            kind: kind(a, "active")?,
            timeout,
            concurrency: int(a, "active", "concurrency", (i64::MIN, i64::MAX), 10)?.max(1) as usize,
            host,
            port: match a.get("port") {
                None => None,
                Some(_) => Some(int(a, "active", "port", (1, 65535), 0)? as u16),
            },
            method,
            path: text("http_path", "/")?,
            body: text("http_req_body", "")?,
            verify,
            req_headers,
            healthy: side(a.get("healthy"), "active.healthy", true, true)?,
            unhealthy: side(a.get("unhealthy"), "active.unhealthy", true, false)?,
        };
        let p = match o.get("passive") {
            None => None,
            Some(v) => object(v, "passive")?,
        };
        if let Some(p) = p {
            kind(p, "passive")?;
        }
        let passive = Passive {
            healthy: side(
                p.and_then(|p| p.get("healthy")),
                "passive.healthy",
                false,
                true,
            )?,
            unhealthy: side(
                p.and_then(|p| p.get("unhealthy")),
                "passive.unhealthy",
                false,
                false,
            )?,
        };
        Ok(Checks {
            active,
            passive,
            passive_configured: p.is_some(),
        })
    }
}

#[derive(Debug, Clone, Copy, PartialEq)]
pub enum Health {
    Healthy,
    Unhealthy,
    MostlyHealthy,
    MostlyUnhealthy,
}

impl Health {
    fn usable(self) -> bool {
        matches!(self, Health::Healthy | Health::MostlyHealthy)
    }
}

/// What a probe or a request found.
#[derive(Debug, Clone, Copy, PartialEq)]
pub enum Outcome {
    /// An HTTP status, or `None` for a response without a valid status line.
    Status(Option<u16>),
    TcpFailure,
    Timeout,
    /// A TCP check that connected.
    Success,
}

#[derive(Debug, Clone, Copy, PartialEq)]
enum Counter {
    Success,
    Http,
    Tcp,
    Timeout,
}

#[derive(Debug, Clone, Default, PartialEq)]
struct Counters {
    success: u8,
    http: u8,
    tcp: u8,
    timeout: u8,
}

/// A target as the owner describes it.
#[derive(Debug, Clone, PartialEq)]
pub struct TargetSpec {
    /// Node host as configured (a name or an address).
    pub host: String,
    /// Port probed: `active.port` or the node's.
    pub port: u16,
    /// `Host` of the probes when it is not `active.host` or the node's own
    /// address: the upstream's rewritten host, or the node's name.
    pub host_header: Option<String>,
}

#[derive(Debug)]
struct Target {
    spec: TargetSpec,
    health: Health,
    counters: Counters,
}

/// Health of the targets of one owner.
#[derive(Debug)]
pub struct Checker {
    checks: Checks,
    source: Value,
    targets: Mutex<Vec<Target>>,
    last_run: Mutex<(Instant, Instant)>,
}

impl Checker {
    pub fn new(checks: Checks, source: Value, specs: Vec<TargetSpec>) -> Checker {
        let now = Instant::now();
        Checker {
            checks,
            source,
            targets: Mutex::new(specs.into_iter().map(Target::new).collect()),
            // the first active check runs one interval after the start
            last_run: Mutex::new((now, now)),
        }
    }

    pub fn checks(&self) -> &Checks {
        &self.checks
    }

    fn lock(&self) -> std::sync::MutexGuard<'_, Vec<Target>> {
        self.targets.lock().unwrap_or_else(|p| p.into_inner())
    }

    /// Keeps the state of the targets still wanted, adds new ones healthy.
    fn sync(&self, specs: Vec<TargetSpec>) {
        let mut targets = self.lock();
        if targets.len() != specs.len() || targets.iter().zip(&specs).any(|(t, s)| t.spec != *s) {
            changed();
        }
        let mut old: Vec<Target> = std::mem::take(&mut *targets);
        for spec in specs {
            match old.iter().position(|t| t.spec == spec) {
                Some(i) => targets.push(old.swap_remove(i)),
                None => targets.push(Target::new(spec)),
            }
        }
    }

    /// Whether the target takes traffic. Unknown targets do.
    pub fn healthy(&self, host: &str, port: u16) -> bool {
        ensure_loop();
        self.lock()
            .iter()
            .find(|t| t.spec.host == host && t.spec.port == port)
            .is_none_or(|t| t.health.usable())
    }

    /// The health of a target, for tests and status pages.
    pub fn health(&self, host: &str, port: u16) -> Option<Health> {
        self.lock()
            .iter()
            .find(|t| t.spec.host == host && t.spec.port == port)
            .map(|t| t.health)
    }

    /// Counts what a request or probe found, against the active or the
    /// passive settings.
    pub fn report(&self, host: &str, port: u16, outcome: Outcome, active: bool) {
        let (healthy, unhealthy) = if active {
            (&self.checks.active.healthy, &self.checks.active.unhealthy)
        } else {
            (&self.checks.passive.healthy, &self.checks.passive.unhealthy)
        };
        let (good, limit, counter) = match outcome {
            Outcome::Success => (true, healthy.successes, Counter::Success),
            Outcome::TcpFailure => (false, unhealthy.tcp_failures, Counter::Tcp),
            Outcome::Timeout => (false, unhealthy.timeouts, Counter::Timeout),
            Outcome::Status(s) => {
                let s = s.unwrap_or(0);
                if healthy.statuses.contains(&s) {
                    (true, healthy.successes, Counter::Success)
                } else if s == 0 || unhealthy.statuses.contains(&s) {
                    (false, unhealthy.http_failures, Counter::Http)
                } else {
                    return;
                }
            }
        };
        let mut targets = self.lock();
        if let Some(t) = targets
            .iter_mut()
            .find(|t| t.spec.host == host && t.spec.port == port)
        {
            t.count(good, limit, counter);
        }
    }

    /// Targets due for an active check now, healthy ones then unhealthy.
    fn due(&self, now: Instant) -> Vec<TargetSpec> {
        let a = &self.checks.active;
        let mut last = self.last_run.lock().unwrap_or_else(|p| p.into_inner());
        let mut modes = Vec::new();
        if a.healthy.interval > 0.0 && now >= last.0 + Duration::from_secs_f64(a.healthy.interval) {
            last.0 = now;
            modes.push(true);
        }
        if a.unhealthy.interval > 0.0
            && now >= last.1 + Duration::from_secs_f64(a.unhealthy.interval)
        {
            last.1 = now;
            modes.push(false);
        }
        drop(last);
        let targets = self.lock();
        modes
            .into_iter()
            .flat_map(|healthy| {
                targets
                    .iter()
                    .filter(move |t| t.health.usable() == healthy)
                    .map(|t| t.spec.clone())
            })
            .collect()
    }

    /// Probes `specs` and counts the outcomes, `concurrency` at a time.
    async fn check(self: Arc<Self>, specs: Vec<TargetSpec>) {
        let n = self.checks.active.concurrency;
        let mut packages: Vec<Vec<TargetSpec>> = vec![Vec::new(); n.min(specs.len())];
        for (i, s) in specs.into_iter().enumerate() {
            packages[i % n].push(s);
        }
        let mut set = tokio::task::JoinSet::new();
        for package in packages {
            let me = self.clone();
            set.spawn(async move {
                for spec in package {
                    let outcome = probe(&me.checks.active, &spec).await;
                    me.report(&spec.host, spec.port, outcome, true);
                }
            });
        }
        while set.join_next().await.is_some() {}
    }
}

impl Target {
    fn new(spec: TargetSpec) -> Target {
        Target {
            spec,
            health: Health::Healthy,
            counters: Counters::default(),
        }
    }

    fn count(&mut self, good: bool, limit: u8, counter: Counter) {
        if limit == 0 {
            return;
        }
        let report = if good {
            Health::Healthy
        } else {
            Health::Unhealthy
        };
        if self.health == report {
            return;
        }
        let c = &mut self.counters;
        let value = match counter {
            Counter::Success => {
                c.success = c.success.saturating_add(1);
                (c.http, c.tcp, c.timeout) = (0, 0, 0);
                c.success
            }
            Counter::Http | Counter::Tcp | Counter::Timeout => {
                c.success = 0;
                let slot = match counter {
                    Counter::Http => &mut c.http,
                    Counter::Tcp => &mut c.tcp,
                    _ => &mut c.timeout,
                };
                *slot = slot.saturating_add(1);
                *slot
            }
        };
        let failures = c.http > 0 || c.tcp > 0 || c.timeout > 0;
        let new = if value >= limit {
            Some(report)
        } else if self.health == Health::Healthy && failures {
            Some(Health::MostlyHealthy)
        } else if self.health == Health::Unhealthy && c.success > 0 {
            Some(Health::MostlyUnhealthy)
        } else {
            None
        };
        if let Some(h) = new {
            if h != self.health {
                log::warn!(
                    "health check: {}:{} is now {h:?}",
                    self.spec.host,
                    self.spec.port
                );
                self.health = h;
                changed();
            }
        }
    }
}

/// The `Host` of a probe: the target's header, else `active.host`, else
/// the node.
fn host_header<'a>(a: &'a Active, t: &'a TargetSpec) -> &'a str {
    t.host_header
        .as_deref()
        .or(a.host.as_deref())
        .unwrap_or(&t.host)
}

/// The probe request, as lua-resty-healthcheck writes it.
pub fn request(a: &Active, t: &TargetSpec) -> String {
    let mut headers = a.req_headers.join("\r\n");
    if !headers.is_empty() {
        headers.push_str("\r\n");
    }
    let host = host_header(a, t);
    if a.body.is_empty() {
        format!(
            "{} {} HTTP/1.1\r\nConnection: close\r\n{headers}Host: {host}\r\n\r\n",
            a.method, a.path
        )
    } else {
        format!(
            "{} {} HTTP/1.1\r\nConnection: close\r\n{headers}Host: {host}\r\nContent-Length: {}\r\n\r\n{}",
            a.method,
            a.path,
            a.body.len(),
            a.body
        )
    }
}

/// The status of an HTTP status line (`HTTP/1.1 200 OK`).
fn status_of(line: &str) -> Option<u16> {
    line.get(..5).filter(|p| p.eq_ignore_ascii_case("http/"))?;
    let rest = &line[5..];
    let (version, rest) = rest.split_once(|c: char| c.is_ascii_whitespace())?;
    let (major, minor) = version.split_once('.')?;
    if major.is_empty()
        || minor.is_empty()
        || !major.bytes().all(|b| b.is_ascii_digit())
        || !minor.bytes().all(|b| b.is_ascii_digit())
    {
        return None;
    }
    let digits: String = rest
        .trim_start()
        .chars()
        .take_while(|c| c.is_ascii_digit())
        .collect();
    digits.parse().ok()
}

async fn exchange<S>(mut s: S, req: &str, limit: Duration) -> Outcome
where
    S: tokio::io::AsyncRead + tokio::io::AsyncWrite + Unpin,
{
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    match tokio::time::timeout(limit, s.write_all(req.as_bytes())).await {
        Err(_) => return Outcome::Timeout,
        Ok(Err(_)) => return Outcome::TcpFailure,
        Ok(Ok(())) => {}
    }
    let mut line = Vec::new();
    let read = async {
        let mut buf = [0u8; 512];
        loop {
            let n = s.read(&mut buf).await?;
            if n == 0 {
                return Ok::<bool, std::io::Error>(false);
            }
            line.extend_from_slice(&buf[..n]);
            if line.contains(&b'\n') {
                return Ok(true);
            }
        }
    };
    match tokio::time::timeout(limit, read).await {
        Err(_) => Outcome::Timeout,
        Ok(Err(_)) | Ok(Ok(false)) => Outcome::TcpFailure,
        Ok(Ok(true)) => {
            let end = line.iter().position(|b| *b == b'\n').unwrap_or(line.len());
            let text = String::from_utf8_lossy(&line[..end]);
            Outcome::Status(status_of(text.trim_end_matches('\r')))
        }
    }
}

/// Probes one target.
pub async fn probe(a: &Active, t: &TargetSpec) -> Outcome {
    let limit = Duration::from_secs_f64(a.timeout.max(0.001));
    let connect = async {
        let addr = tokio::net::lookup_host((t.host.as_str(), t.port))
            .await?
            .next()
            .ok_or_else(|| std::io::Error::other("no address"))?;
        tokio::net::TcpStream::connect(addr).await
    };
    let stream = match tokio::time::timeout(limit, connect).await {
        Err(_) => return Outcome::Timeout,
        Ok(Err(_)) => return Outcome::TcpFailure,
        Ok(Ok(s)) => s,
    };
    let req = request(a, t);
    match a.kind {
        Kind::Tcp => Outcome::Success,
        Kind::Http => exchange(stream, &req, limit).await,
        Kind::Https => {
            let sni = t
                .host_header
                .as_deref()
                .or(a.host.as_deref())
                .unwrap_or(&t.host);
            match tokio::time::timeout(limit, tls(stream, sni, a.verify)).await {
                Ok(Ok(s)) => exchange(s, &req, limit).await,
                // the library counts any failed handshake as a TCP failure
                _ => Outcome::TcpFailure,
            }
        }
    }
}

pub(crate) async fn tls(
    stream: tokio::net::TcpStream,
    sni: &str,
    verify: bool,
) -> Result<tokio_openssl::SslStream<tokio::net::TcpStream>, String> {
    use openssl::ssl::{SslConnector, SslMethod, SslVerifyMode};
    let mut b = SslConnector::builder(SslMethod::tls()).map_err(|e| e.to_string())?;
    if !verify {
        b.set_verify(SslVerifyMode::NONE);
    }
    let mut conf = b.build().configure().map_err(|e| e.to_string())?;
    conf.set_verify_hostname(verify);
    let ssl = conf.into_ssl(sni).map_err(|e| e.to_string())?;
    let mut s = tokio_openssl::SslStream::new(ssl, stream).map_err(|e| e.to_string())?;
    std::pin::Pin::new(&mut s)
        .connect()
        .await
        .map_err(|e| e.to_string())?;
    Ok(s)
}

/// A node as its checker sees it.
#[derive(Debug, Clone, PartialEq)]
pub struct NodeState {
    pub host: String,
    pub port: u16,
    pub health: Health,
    /// The counts toward the next change, as APISIX's Control API shows them.
    pub success: u8,
    pub http_failure: u8,
    pub tcp_failure: u8,
    pub timeout_failure: u8,
}

/// The nodes of one checker.
#[derive(Debug, Clone, PartialEq)]
pub struct CheckerState {
    /// `upstreams/u1`, `routes/r1`...: the name APISIX's Control API gives
    /// it, without `/apisix/`.
    pub owner: String,
    pub kind: Kind,
    pub nodes: Vec<NodeState>,
}

impl Health {
    /// As APISIX's Control API writes it.
    pub fn as_str(self) -> &'static str {
        match self {
            Health::Healthy => "healthy",
            Health::Unhealthy => "unhealthy",
            Health::MostlyHealthy => "mostly_healthy",
            Health::MostlyUnhealthy => "mostly_unhealthy",
        }
    }
}

impl Kind {
    pub fn as_str(self) -> &'static str {
        match self {
            Kind::Http => "http",
            Kind::Https => "https",
            Kind::Tcp => "tcp",
        }
    }
}

static GENERATION: AtomicU64 = AtomicU64::new(0);

fn changed() {
    GENERATION.fetch_add(1, Ordering::Relaxed);
}

/// Moves whenever a node's health changes or a checker's nodes do: a
/// reporter compares it to tell when to send [`states`] again. A checker
/// that goes away does not move it (the next periodic report leaves it out).
pub fn generation() -> u64 {
    GENERATION.load(Ordering::Relaxed)
}

/// Every live checker, by owner.
pub fn states() -> Vec<CheckerState> {
    let live: Vec<(String, Arc<Checker>)> = {
        let mut r = registry();
        r.by_owner.retain(|_, w| w.strong_count() > 0);
        r.by_owner
            .iter()
            .filter_map(|(o, w)| Some((o.clone(), w.upgrade()?)))
            .collect()
    };
    let mut out: Vec<CheckerState> = live
        .into_iter()
        .map(|(owner, c)| CheckerState {
            owner,
            kind: c.checks.active.kind,
            nodes: c
                .lock()
                .iter()
                .map(|t| NodeState {
                    host: t.spec.host.clone(),
                    port: t.spec.port,
                    health: t.health,
                    success: t.counters.success,
                    http_failure: t.counters.http,
                    tcp_failure: t.counters.tcp,
                    timeout_failure: t.counters.timeout,
                })
                .collect(),
        })
        .collect();
    out.sort_by(|a, b| a.owner.cmp(&b.owner));
    out
}

#[derive(Default)]
struct Registry {
    by_owner: HashMap<String, Weak<Checker>>,
}

fn registry() -> std::sync::MutexGuard<'static, Registry> {
    static REGISTRY: OnceLock<Mutex<Registry>> = OnceLock::new();
    REGISTRY
        .get_or_init(Default::default)
        .lock()
        .unwrap_or_else(|p| p.into_inner())
}

/// The checker of `owner`: the one it had when its checks are the same
/// (its targets brought up to date), else a new one.
pub fn checker(
    owner: &str,
    source: &Value,
    specs: Vec<TargetSpec>,
) -> Result<Arc<Checker>, String> {
    let checks = Checks::parse(source)?;
    let mut r = registry();
    r.by_owner.retain(|_, w| w.strong_count() > 0);
    if let Some(c) = r.by_owner.get(owner).and_then(Weak::upgrade) {
        if c.source == *source {
            c.sync(specs);
            return Ok(c);
        }
    }
    let c = Arc::new(Checker::new(checks, source.clone(), specs));
    r.by_owner.insert(owner.to_string(), Arc::downgrade(&c));
    drop(r);
    changed();
    ensure_loop();
    Ok(c)
}

/// Starts the active checks, once, on a thread and runtime of their own:
/// the configuration is compiled where no runtime runs, or on one that
/// only runs while it fetches (a file or Admin API poll), so they cannot
/// wait for the first request to find one.
fn ensure_loop() {
    static STARTED: AtomicBool = AtomicBool::new(false);
    if STARTED.load(Ordering::Relaxed) || STARTED.swap(true, Ordering::AcqRel) {
        return;
    }
    let started = std::thread::Builder::new()
        .name("health-checks".into())
        .spawn(|| {
            let rt = match tokio::runtime::Builder::new_current_thread()
                .enable_all()
                .build()
            {
                Ok(rt) => rt,
                Err(e) => return log::error!("health checks: runtime: {e}"),
            };
            rt.block_on(checks_loop());
        });
    if let Err(e) = started {
        log::error!("health checks: thread: {e}");
        STARTED.store(false, Ordering::Release);
    }
}

async fn checks_loop() {
    // lua-resty-healthcheck looks for due checks every 0.1 s
    let mut tick = tokio::time::interval(Duration::from_millis(100));
    tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    loop {
        tick.tick().await;
        let live: Vec<Arc<Checker>> = {
            let mut r = registry();
            r.by_owner.retain(|_, w| w.strong_count() > 0);
            r.by_owner.values().filter_map(Weak::upgrade).collect()
        };
        let now = Instant::now();
        for c in live {
            let due = c.due(now);
            if !due.is_empty() {
                tokio::spawn(c.check(due));
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn spec(host: &str, port: u16) -> TargetSpec {
        TargetSpec {
            host: host.into(),
            port,
            host_header: None,
        }
    }

    #[test]
    fn states_list_each_checker_by_owner_and_changes_move_the_generation() {
        let source = json!({"active": {"type": "tcp", "healthy": {"interval": 3600},
            "unhealthy": {"interval": 3600, "tcp_failures": 2}}});
        let c = checker(
            "upstreams/states-test",
            &source,
            vec![spec("10.9.0.1", 80), spec("10.9.0.2", 81)],
        )
        .unwrap();
        let find = || {
            states()
                .into_iter()
                .find(|s| s.owner == "upstreams/states-test")
                .expect("listed")
        };
        let s = find();
        assert_eq!(s.kind, Kind::Tcp);
        assert_eq!(s.nodes.len(), 2);
        assert!(s.nodes.iter().all(|n| n.health == Health::Healthy));

        let before = generation();
        c.report("10.9.0.1", 80, Outcome::TcpFailure, true);
        assert!(generation() > before, "a change of health is seen");
        let n = find().nodes.into_iter().find(|n| n.port == 80).unwrap();
        assert_eq!((n.health, n.tcp_failure), (Health::MostlyHealthy, 1));

        let same = generation();
        c.report("10.9.0.2", 81, Outcome::Success, true);
        assert_eq!(generation(), same, "no change, no new generation");
        c.report("10.9.0.1", 80, Outcome::TcpFailure, true);
        assert_eq!(find().nodes[0].health, Health::Unhealthy);

        drop(c);
        assert!(states().iter().all(|s| s.owner != "upstreams/states-test"));
    }

    #[test]
    fn defaults_follow_apisix_schema_and_the_library() {
        let c = Checks::parse(&json!({"active": {}})).unwrap();
        assert_eq!(c.active.kind, Kind::Http);
        assert_eq!(c.active.timeout, 1.0);
        assert_eq!(c.active.concurrency, 10);
        assert_eq!(c.active.path, "/");
        assert_eq!(c.active.method, "GET");
        assert!(c.active.verify);
        // without the objects, no intervals: nothing is probed
        assert_eq!(c.active.healthy.interval, 0.0);
        assert_eq!(c.active.unhealthy.interval, 0.0);
        assert_eq!(c.active.healthy.statuses, vec![200, 302]);
        assert_eq!(c.active.unhealthy.http_failures, 5);
        assert!(!c.passive_configured);
        assert_eq!(c.passive.unhealthy.statuses, vec![429, 500, 503]);
        assert_eq!(c.passive.unhealthy.timeouts, 7);

        let c = Checks::parse(
            &json!({"active": {"healthy": {}, "unhealthy": {"timeouts": 2}},
            "passive": {"unhealthy": {"http_statuses": [502]}}}),
        )
        .unwrap();
        assert_eq!(c.active.healthy.interval, 1.0);
        assert_eq!(c.active.unhealthy.interval, 1.0);
        assert_eq!(c.active.unhealthy.timeouts, 2);
        assert!(c.passive_configured);
        assert_eq!(c.passive.unhealthy.statuses, vec![502]);
        assert_eq!(c.passive.healthy.successes, 5);
    }

    #[test]
    fn invalid_checks_are_refused() {
        for bad in [
            json!({}),
            json!({"passive": {}}),
            json!({"active": {"type": "udp"}}),
            json!({"active": {"http_method": "FETCH"}}),
            json!({"active": {"port": 0}}),
            json!({"active": {"healthy": {"interval": 0}}}),
            json!({"active": {"healthy": {"successes": 255}}}),
            json!({"active": {"healthy": {"http_statuses": []}}}),
            json!({"active": {"healthy": {"http_statuses": [100]}}}),
            json!({"active": {"healthy": {"http_statuses": [200, 200]}}}),
            json!({"active": {"req_headers": []}}),
            json!({"active": {}, "passive": {"unhealthy": {"timeouts": 255}}}),
        ] {
            assert!(Checks::parse(&bad).is_err(), "{bad}");
        }
        // passive counters may be 0: that kind of failure is not counted
        assert!(
            Checks::parse(&json!({"active": {}, "passive": {"unhealthy": {"timeouts": 0}}}))
                .is_ok()
        );
    }

    fn checker_of(conf: Value) -> Checker {
        Checker::new(Checks::parse(&conf).unwrap(), conf, vec![spec("a", 80)])
    }

    #[test]
    fn failures_move_a_target_through_mostly_healthy() {
        let c = checker_of(json!({"active": {"unhealthy": {"http_failures": 3}}}));
        assert_eq!(c.health("a", 80), Some(Health::Healthy));
        c.report("a", 80, Outcome::Status(Some(500)), true);
        assert_eq!(c.health("a", 80), Some(Health::MostlyHealthy));
        assert!(c.healthy("a", 80), "mostly healthy still takes traffic");
        c.report("a", 80, Outcome::Status(Some(500)), true);
        // a status in neither list is ignored
        c.report("a", 80, Outcome::Status(Some(418)), true);
        c.report("a", 80, Outcome::Status(Some(500)), true);
        assert_eq!(c.health("a", 80), Some(Health::Unhealthy));
        assert!(!c.healthy("a", 80));
        // more failures change nothing; successes rise again
        c.report("a", 80, Outcome::TcpFailure, true);
        c.report("a", 80, Outcome::Status(Some(200)), true);
        assert_eq!(c.health("a", 80), Some(Health::MostlyUnhealthy));
        assert!(!c.healthy("a", 80));
        c.report("a", 80, Outcome::Status(Some(302)), true);
        assert_eq!(c.health("a", 80), Some(Health::Healthy));
    }

    #[test]
    fn a_success_clears_failures_and_counters_are_separate() {
        let c = checker_of(
            json!({"active": {"unhealthy": {"http_failures": 2, "tcp_failures": 2, "timeouts": 2}}}),
        );
        c.report("a", 80, Outcome::Status(Some(500)), true);
        c.report("a", 80, Outcome::Status(Some(200)), true);
        // the success cleared the HTTP failure: one more is not enough
        c.report("a", 80, Outcome::Status(Some(500)), true);
        assert_eq!(c.health("a", 80), Some(Health::MostlyHealthy));
        c.report("a", 80, Outcome::Timeout, true);
        assert_eq!(c.health("a", 80), Some(Health::MostlyHealthy));
        c.report("a", 80, Outcome::Timeout, true);
        assert_eq!(c.health("a", 80), Some(Health::Unhealthy));
        // an invalid status line is an HTTP failure
        let c = checker_of(json!({"active": {"unhealthy": {"http_failures": 1}}}));
        c.report("a", 80, Outcome::Status(None), true);
        assert_eq!(c.health("a", 80), Some(Health::Unhealthy));
    }

    #[test]
    fn passive_reports_use_passive_settings_and_zero_disables() {
        let c = checker_of(
            json!({"active": {}, "passive": {"unhealthy": {"http_statuses": [502], "http_failures": 1, "tcp_failures": 0}}}),
        );
        c.report("a", 80, Outcome::Status(Some(500)), false);
        assert_eq!(
            c.health("a", 80),
            Some(Health::Healthy),
            "500 is not listed"
        );
        c.report("a", 80, Outcome::TcpFailure, false);
        c.report("a", 80, Outcome::TcpFailure, false);
        assert_eq!(c.health("a", 80), Some(Health::Healthy), "tcp failures off");
        c.report("a", 80, Outcome::Status(Some(502)), false);
        assert_eq!(c.health("a", 80), Some(Health::Unhealthy));
        // unknown targets take traffic and ignore reports
        assert!(c.healthy("b", 80));
        c.report("b", 80, Outcome::TcpFailure, false);
    }

    #[test]
    fn registry_keeps_state_while_the_checks_stay() {
        let conf = json!({"active": {"unhealthy": {"http_failures": 1}}});
        let a = checker("test/registry", &conf, vec![spec("a", 80), spec("b", 80)]).unwrap();
        a.report("a", 80, Outcome::Status(Some(500)), true);
        // a new revision: node b goes, node c comes, node a keeps its state
        let b = checker("test/registry", &conf, vec![spec("a", 80), spec("c", 80)]).unwrap();
        assert!(Arc::ptr_eq(&a, &b));
        assert_eq!(b.health("a", 80), Some(Health::Unhealthy));
        assert_eq!(b.health("b", 80), None);
        assert_eq!(b.health("c", 80), Some(Health::Healthy));
        // other checks: a new checker
        let other = json!({"active": {"unhealthy": {"http_failures": 2}}});
        let c = checker("test/registry", &other, vec![spec("a", 80)]).unwrap();
        assert!(!Arc::ptr_eq(&a, &c));
        assert_eq!(c.health("a", 80), Some(Health::Healthy));
    }

    #[test]
    fn due_targets_follow_their_interval() {
        let c = checker_of(
            json!({"active": {"healthy": {"interval": 2}, "unhealthy": {"interval": 1, "http_failures": 1}}}),
        );
        let start = Instant::now();
        assert!(c.due(start).is_empty(), "not before one interval");
        assert!(
            c.due(start + Duration::from_millis(1100)).is_empty(),
            "the healthy one waits 2 s"
        );
        assert_eq!(
            c.due(start + Duration::from_millis(2100)),
            vec![spec("a", 80)]
        );
        c.report("a", 80, Outcome::Status(Some(500)), true);
        assert_eq!(
            c.due(start + Duration::from_millis(3200)),
            vec![spec("a", 80)]
        );
    }

    #[test]
    fn probe_requests_and_status_lines() {
        let c = Checks::parse(&json!({"active": {"http_path": "/hc", "host": "svc.local",
            "req_headers": ["Authorization: Bearer x"]}}))
        .unwrap();
        assert_eq!(
            request(&c.active, &spec("10.0.0.1", 80)),
            "GET /hc HTTP/1.1\r\nConnection: close\r\nAuthorization: Bearer x\r\nHost: svc.local\r\n\r\n"
        );
        let mut t = spec("node.internal", 80);
        t.host_header = Some("rewritten".into());
        let c = Checks::parse(&json!({"active": {"http_method": "POST", "http_req_body": "ping"}}))
            .unwrap();
        assert_eq!(
            request(&c.active, &t),
            "POST / HTTP/1.1\r\nConnection: close\r\nHost: rewritten\r\nContent-Length: 4\r\n\r\nping"
        );
        assert_eq!(status_of("HTTP/1.1 503 Service Unavailable"), Some(503));
        assert_eq!(status_of("http/1.0 200"), Some(200));
        assert_eq!(status_of("HTTP/2 200"), None);
        assert_eq!(status_of("garbage"), None);
    }

    #[tokio::test]
    async fn probes_report_statuses_failures_and_timeouts() {
        use tokio::io::{AsyncReadExt, AsyncWriteExt};
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let port = listener.local_addr().unwrap().port();
        tokio::spawn(async move {
            loop {
                let (mut s, _) = listener.accept().await.unwrap();
                let mut buf = [0u8; 1024];
                let n = s.read(&mut buf).await.unwrap();
                let req = String::from_utf8_lossy(&buf[..n]).to_string();
                if req.starts_with("GET /slow") {
                    tokio::time::sleep(Duration::from_secs(5)).await;
                }
                let answer = if req.starts_with("GET /hc") {
                    "HTTP/1.1 204 No Content\r\n\r\n"
                } else {
                    "HTTP/1.1 503 Busy\r\n\r\n"
                };
                let _ = s.write_all(answer.as_bytes()).await;
            }
        });
        let active = |path: &str, kind: &str| {
            Checks::parse(&json!({"active": {"http_path": path, "type": kind, "timeout": 0.3}}))
                .unwrap()
                .active
        };
        let t = spec("127.0.0.1", port);
        assert_eq!(
            probe(&active("/hc", "http"), &t).await,
            Outcome::Status(Some(204))
        );
        assert_eq!(
            probe(&active("/x", "http"), &t).await,
            Outcome::Status(Some(503))
        );
        assert_eq!(probe(&active("/slow", "http"), &t).await, Outcome::Timeout);
        assert_eq!(probe(&active("/", "tcp"), &t).await, Outcome::Success);
        // a closed port
        let closed = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let dead = spec("127.0.0.1", closed.local_addr().unwrap().port());
        drop(closed);
        assert_eq!(probe(&active("/", "tcp"), &dead).await, Outcome::TcpFailure);
        assert_eq!(
            probe(&active("/", "https"), &dead).await,
            Outcome::TcpFailure
        );
    }
}
