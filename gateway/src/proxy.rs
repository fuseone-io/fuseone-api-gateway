// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The Pingora proxy: maps each request phase onto routing, the plugin chain
//! and the selected upstream.

use crate::config::Node;
use crate::dns::DnsCache;
use crate::engine::Compiled;
use crate::gzip::{self, Gzip};
use crate::health;
use crate::lb::{Balancer, PassHost};
use crate::metrics::metrics;
use crate::mirror;
use crate::pipeline::{self, BodyFilters};
use crate::plugins::{observability, PluginCtx, Reply, RequestBody, RequestInfo};
use crate::provider::Store;
use crate::router::normalize_host;
use crate::tls::{normalize_sni, CertStore, ClientTls};
use crate::upstream_tls;
use async_trait::async_trait;
use bytes::Bytes;
use log::warn;
use pingora::http::{RequestHeader, ResponseHeader};
use pingora::prelude::*;
use pingora::protocols::ALPN;
use std::sync::Arc;
use std::time::{Duration, Instant};

pub const SERVER: &str = "fuseone-gw";

/// Size of Pingora's retry buffer, from which it sends upstream a body read
/// before proxying. A body over it is sent whole only when its length is
/// declared (see [`read_body`]).
pub const REPLAY_LIMIT: usize = 64 * 1024;

/// How a body read for the plugins reaches the upstream.
#[derive(Debug, Clone, Copy, PartialEq)]
enum Replay {
    /// Nothing was read: it is proxied as it arrives.
    Untouched,
    /// Pingora's retry buffer holds all of it.
    Whole,
    /// The retry buffer holds the last bytes only: Pingora sends them once,
    /// and the request body filter puts the whole body in their place.
    Tail,
    /// Read past the retry buffer with no declared length: cannot be sent.
    Lost,
}

/// Reads the request body, up to `limit` bytes, for the plugins that need it.
///
/// Pingora sends upstream what its retry buffer kept, and only when it kept
/// everything it was given. With a declared length, the buffer is turned on
/// for the last `REPLAY_LIMIT` bytes or fewer, so it keeps them and its replay
/// stands for the whole body (no read exceeds `REPLAY_LIMIT`, so the last
/// bytes are never read before it is on). Chunked bodies are buffered from
/// the start, and are lost past `REPLAY_LIMIT`.
async fn read_body(session: &mut Session, limit: usize) -> Result<(RequestBody, Replay)> {
    let declared = session
        .req_header()
        .headers
        .get("content-length")
        .and_then(|v| v.to_str().ok())
        .and_then(|v| v.trim().parse::<u64>().ok());
    let mut data = Vec::new();
    if declared.is_some_and(|d| d > limit as u64) {
        let body = RequestBody {
            data: Bytes::new(),
            complete: false,
            declared,
        };
        return Ok((body, Replay::Untouched));
    }
    let mut buffering = false;
    loop {
        let left = declared.map(|d| d.saturating_sub(data.len() as u64));
        if !buffering && left.is_none_or(|l| l <= REPLAY_LIMIT as u64) {
            session.enable_retry_buffering();
            buffering = true;
        }
        let Some(chunk) = session.read_request_body().await? else {
            break;
        };
        data.extend_from_slice(&chunk);
        if data.len() > limit {
            let body = RequestBody {
                data: data.into(),
                complete: false,
                declared,
            };
            return Ok((body, Replay::Lost));
        }
    }
    let replay = match (data.len() <= REPLAY_LIMIT, declared) {
        (true, _) => Replay::Whole,
        (false, Some(_)) => Replay::Tail,
        (false, None) => Replay::Lost,
    };
    let body = RequestBody {
        data: data.into(),
        complete: true,
        declared,
    };
    Ok((body, replay))
}

/// Keeps a body read for the plugins, to be sent on as [`read_body`] says.
fn keep_body(ctx: &mut Ctx, body: RequestBody, replay: Replay) {
    if replay == Replay::Tail {
        ctx.replay_whole = Some(body.data.clone());
    }
    ctx.body_replay = replay;
    ctx.plugin.request_body = Some(body);
}

/// Reads the body of a request whose GraphQL operation is in it, before
/// routes or flows match on the operation. A body declaring more than the
/// operation may take is left unread: the operation is then unknown, and
/// the plugins read the body as they would have.
async fn read_graphql_body(session: &mut Session, ctx: &mut Ctx) -> Result<()> {
    let (body, replay) = read_body(session, crate::graphql::MAX_SIZE).await?;
    if replay != Replay::Untouched {
        keep_body(ctx, body, replay);
    }
    Ok(())
}

/// The request declares a body.
fn has_body(req: &RequestHeader) -> bool {
    req.headers.contains_key("transfer-encoding")
        || req
            .headers
            .get("content-length")
            .and_then(|v| v.to_str().ok())
            .and_then(|v| v.trim().parse::<u64>().ok())
            .is_some_and(|n| n > 0)
}

/// Answers a request the WAF stopped, in block mode.
async fn waf_stopped(session: &mut Session, ctx: &mut Ctx) -> Result<bool> {
    let Some(block) = ctx.waf.as_ref().and_then(|i| i.blocked()).cloned() else {
        return Ok(false);
    };
    let mut reply = Reply::status_page(block.status);
    if let Some(location) = block.location {
        reply.headers.push(("location".to_string(), location));
    }
    send_reply(session, reply, ctx).await?;
    Ok(true)
}

/// Headers the gateway can replace or remove after receipt.
const FORWARDED: [&str; 5] = [
    "x-forwarded-for",
    "x-forwarded-proto",
    "x-forwarded-host",
    "x-forwarded-port",
    "forwarded",
];

/// What the WAF found in a request.
struct WafOutcome {
    profile: String,
    verdict: &'static str,
    /// As [`crate::waf::Inspection::matches_json`].
    rules: Option<String>,
}

/// Counts and logs what the WAF found, and ends its transaction.
fn waf_done(inspection: crate::waf::Inspection, route: &str) -> WafOutcome {
    let inspection = inspection.finish();
    let profile = inspection.profile().to_string();
    let matched = inspection.matched();
    let verdict = match (inspection.blocked(), matched.is_empty()) {
        (Some(b), _) => {
            warn!(
                "waf: route {route:?}, profile {profile:?}: blocked by rule {}, matched {matched:?}",
                b.rule_id
            );
            "blocked"
        }
        (None, false) => {
            warn!("waf: route {route:?}, profile {profile:?}: matched {matched:?}");
            "detected"
        }
        (None, true) => "pass",
    };
    crate::metrics::metrics()
        .waf_requests
        .with_label_values(&[profile.as_str(), verdict])
        .inc();
    WafOutcome {
        profile,
        verdict,
        rules: inspection.matches_json(),
    }
}

pub(crate) const CONSUMER_HEADERS: [&str; 3] = [
    "x-consumer-username",
    "x-credential-identifier",
    "x-consumer-custom-id",
];

/// The request without a WebSocket (or other) upgrade, as APISIX sends it
/// on a route without `enable_websocket`: no `Upgrade`, and no `Connection`
/// naming it. Applied after the plugins' header changes, so one setting
/// them (proxy-rewrite) does not open the tunnel either.
fn without_upgrade(up: &mut RequestHeader) {
    up.remove_header(&http::header::UPGRADE);
    let names_upgrade = up
        .headers
        .get_all(http::header::CONNECTION)
        .iter()
        .filter_map(|v| v.to_str().ok())
        .flat_map(|v| v.split(','))
        .any(|t| t.trim().eq_ignore_ascii_case("upgrade"));
    if names_upgrade {
        up.remove_header(&http::header::CONNECTION);
    }
}

/// `uri` without the query arguments named in `drop`.
/// `uri` with its query string replaced by `args` (none when empty).
pub(crate) fn with_query(uri: &str, args: &str) -> String {
    let path = uri.split_once('?').map_or(uri, |(path, _)| path);
    if args.is_empty() {
        path.to_string()
    } else {
        format!("{path}?{args}")
    }
}

pub(crate) fn without_query_args(uri: &str, drop: &[String]) -> String {
    let Some((path, query)) = uri.split_once('?') else {
        return uri.to_string();
    };
    if drop.is_empty() {
        return uri.to_string();
    }
    let kept: Vec<&str> = query
        .split('&')
        .filter(|pair| {
            let name = pair.split_once('=').map_or(*pair, |(k, _)| k);
            !drop.iter().any(|d| d == name)
        })
        .collect();
    if kept.is_empty() {
        path.to_string()
    } else {
        format!("{path}?{}", kept.join("&"))
    }
}

pub struct Gateway {
    pub store: Store,
    pub dns: Arc<DnsCache>,
    /// Idle seconds of a kept-alive client connection.
    pub keepalive_secs: u64,
    /// Connect, send and read timeout of an upstream that sets none.
    pub upstream_timeout: Duration,
}

pub struct Ctx {
    cfg: Arc<Compiled>,
    route: Option<usize>,
    plugin: PluginCtx,
    node: Option<Node>,
    /// Nodes tried for this request, the current one last.
    tried: Vec<Node>,
    /// The key of a `chash` upstream, taken once the plugins ran.
    hash_key: Option<String>,
    /// No further node is tried after this (the upstream's retry_timeout).
    retry_deadline: Option<Instant>,
    /// The upstream proxied to: the route's, or one chosen by a plugin.
    balancer: Option<Arc<Balancer>>,
    /// The request path normalized (nginx's `$uri`), and what to send
    /// upstream instead of the client's path, if anything (see `uri`).
    path: String,
    forward_path: Option<String>,
    /// The Host header as sent, and normalized (no port, lowercase).
    host: String,
    norm_host: String,
    client_ip: String,
    /// The downstream connection is TLS.
    https: bool,
    started: Instant,
    /// Request body bytes proxied so far (client-control).
    body_bytes: u64,
    /// Body being buffered for the plugins' body filters.
    body: Option<(BodyFilters, pipeline::Held)>,
    /// Encoder of a response being compressed (gzip plugin).
    gzip: Option<Gzip>,
    /// Copy of the request being put together (proxy-mirror).
    mirror: Option<mirror::Pending>,
    /// The whole body, read for the plugins, that stands in for the last
    /// bytes Pingora replays (see [`Replay::Tail`]).
    replay_whole: Option<Bytes>,
    body_replay: Replay,
    /// Unix time the request started, for the loggers.
    started_at: f64,
    /// When the upstream was picked, and how long after that it was
    /// connected, sent its headers and finished its response.
    upstream_started: Option<Instant>,
    upstream_connect: Option<Duration>,
    upstream_header: Option<Duration>,
    upstream_done: Option<Duration>,
    /// Request headers sent upstream, kept for the loggers.
    upstream_headers: Option<http::HeaderMap>,
    /// `ip:port` of the upstream node.
    upstream_addr: Option<String>,
    /// The client's session, wrapped to send a plugin's body upstream for
    /// a request that had none (see [`crate::inject`]).
    injected: Option<crate::inject::Slot>,
    /// The WAF's inspection of this request, ended when it is logged.
    waf: Option<crate::waf::Inspection>,
    /// What the WAF found, for the log store, once the request is done.
    waf_outcome: Option<WafOutcome>,
    /// The plans decision on the call, for the access log.
    plan_decision: Option<crate::plans::call::Decision>,
}

impl Ctx {
    fn route_label(&self) -> &str {
        self.route
            .map(|i| self.cfg.routes[i].id.as_str())
            .unwrap_or("")
    }
}

/// Plugin header changes, in APISIX order: set, then add, then defaults.
fn apply_response_headers(h: &mut ResponseHeader, p: &PluginCtx) -> Result<()> {
    for (k, v) in &p.response_headers {
        h.insert_header(k.clone(), v.as_str())?;
    }
    for (k, v) in &p.response_add_headers {
        h.append_header(k.clone(), v.as_str())?;
    }
    for (k, v) in &p.response_default_headers {
        if h.headers.get(k.as_str()).is_none_or(|v| v.is_empty()) {
            h.insert_header(k.clone(), v.as_str())?;
        }
    }
    Ok(())
}

/// Merge after header filters: response-rewrite can replace Vary and gzip
/// can append another line. Keep the first spelling of each field name.
fn merge_vary(h: &mut ResponseHeader, names: &[String]) -> Result<()> {
    if names.is_empty() {
        return Ok(());
    }
    let mut seen = std::collections::HashSet::new();
    let mut merged = Vec::new();
    for name in h
        .headers
        .get_all("vary")
        .iter()
        .filter_map(|v| v.to_str().ok())
        .flat_map(|v| v.split(','))
        .chain(names.iter().map(String::as_str))
        .map(str::trim)
        .filter(|n| !n.is_empty())
    {
        if name == "*" {
            merged.clear();
            merged.push("*");
            break;
        }
        if seen.insert(name.to_ascii_lowercase()) {
            merged.push(name);
        }
    }
    let value = merged.join(", ");
    h.insert_header("vary", value)?;
    Ok(())
}

/// The request as plugins see it, for the phases after routing.
fn request_info<'a>(
    req: &'a RequestHeader,
    cfg: &'a Compiled,
    route: Option<usize>,
    path: &'a str,
    host: &'a str,
    client_ip: &'a str,
    https: bool,
) -> RequestInfo<'a> {
    let route = route.map(|i| &cfg.routes[i]);
    RequestInfo {
        method: req.method.as_str(),
        path,
        query: req.uri.query(),
        host,
        headers: &req.headers,
        client_ip,
        https,
        http10: req.version < http::Version::HTTP_11,
        route_id: route.map_or("", |r| r.id.as_str()),
        service_id: route.and_then(|r| r.service_id.as_deref()),
    }
}

/// Notes the encoding of a response body the loggers keep a copy of (call
/// before the gateway compresses it).
fn note_response_encoding(p: &mut PluginCtx, resp: &ResponseHeader) {
    if p.capture_response_body > 0 {
        p.captured_response_encoding = resp
            .headers
            .get("content-encoding")
            .and_then(|v| v.to_str().ok())
            .map(str::to_string);
    }
}

/// Keeps a copy of response body bytes for the loggers, up to what they
/// asked for.
fn capture_response_body(p: &mut PluginCtx, chunk: &[u8]) {
    crate::plugins::ai::cache::capture(p, chunk);
    crate::plugins::cache::proxy_cache::capture(p, chunk);
    if p.capture_response_body == 0 {
        return;
    }
    let room = p
        .capture_response_body
        .saturating_sub(p.captured_response_body.len());
    p.captured_response_body
        .extend_from_slice(&chunk[..chunk.len().min(room)]);
}

/// Bytes of a header block on the wire: start line, headers, blank line.
fn header_bytes<'a>(start_line: usize, headers: impl Iterator<Item = (&'a str, usize)>) -> u64 {
    let fields: usize = headers.map(|(k, v)| k.len() + 2 + v + 2).sum();
    (start_line + 2 + fields + 2) as u64
}

fn version_name(v: http::Version) -> &'static str {
    match v {
        http::Version::HTTP_09 => "HTTP/0.9",
        http::Version::HTTP_10 => "HTTP/1.0",
        http::Version::HTTP_2 => "HTTP/2.0",
        http::Version::HTTP_3 => "HTTP/3.0",
        _ => "HTTP/1.1",
    }
}

/// The client's headers with the plugins' changes, for the log of a request
/// that never reached the upstream.
fn edited_headers(req: &http::HeaderMap, p: &PluginCtx) -> http::HeaderMap {
    let mut h = req.clone();
    for name in &p.remove_headers {
        h.remove(name.as_str());
    }
    for (k, v) in &p.set_headers {
        if let (Ok(k), Ok(v)) = (
            http::HeaderName::from_bytes(k.as_bytes()),
            http::HeaderValue::from_str(v),
        ) {
            h.insert(k, v);
        }
    }
    for (k, v) in &p.add_headers {
        if let (Ok(k), Ok(v)) = (
            http::HeaderName::from_bytes(k.as_bytes()),
            http::HeaderValue::from_str(v),
        ) {
            h.append(k, v);
        }
    }
    h
}

/// The address X-Forwarded-For gets: the connection's, the hop the request
/// came through. When real-ip (the plugin) replaced the client, the client
/// as APISIX does.
fn hop(ctx: &Ctx) -> &str {
    ctx.plugin.peer_ip.as_deref().unwrap_or(&ctx.client_ip)
}

/// The client the WAF sees (`REMOTE_ADDR`): the one taken from a trusted
/// proxy's header, with the connection's port.
fn client_for_waf(
    client_ip: &str,
    conn: Option<std::net::SocketAddr>,
) -> Option<std::net::SocketAddr> {
    let conn = conn?;
    let ip = client_ip.parse().unwrap_or(conn.ip());
    Some(std::net::SocketAddr::new(ip, conn.port()))
}

/// APISIX's client certificate checks of an HTTPS request: 400 when the
/// connection's certificate entry checks clients and this one has no valid
/// certificate (unless `skip_mtls_uri_regex` lets its path through); 421
/// when the host's entry checks clients but the handshake was for another
/// server name (its certificate was not asked for that entry).
fn mtls_refusal(
    tls: Option<&ClientTls>,
    certs: &CertStore,
    host: &str,
    path: &str,
    raw_path: &str,
) -> Option<u16> {
    if let Some(t) = tls {
        if let Some(client) = t.client() {
            if !t.verified() && !client.skips(path, raw_path) {
                match t.verify() {
                    "NONE" => log::error!("client certificate was not present"),
                    v => log::error!("client certificate verification is not passed: {v}"),
                }
                return Some(400);
            }
        }
    }
    let host = normalize_sni(host);
    let checks = certs.lookup(&host).is_some_and(|c| c.client.is_some());
    if checks && tls.and_then(ClientTls::sni) != Some(host.as_str()) {
        log::error!(
            "request SNI {} does not match host {host} for an mTLS-enabled SSL configuration",
            tls.and_then(ClientTls::sni).unwrap_or_default()
        );
        return Some(421);
    }
    None
}

/// X-Forwarded-Proto, -Host and -Port, as APISIX 3.21 sets them before any
/// plugin runs when no peer is trusted (its nginx.conf): the scheme, the Host
/// header as sent (with its port), and the Host header's port or else the
/// listener's. What the client sent under those names is replaced, and its
/// `Forwarded` dropped.
///
/// With `--trusted-addresses`, as APISIX 3.21 then: a trusted peer's own
/// values (those it sent, not empty) are kept, for the upstream and the
/// plugins (redirect's `http_to_https` behind a TLS-terminating proxy); any
/// other peer's X-Forwarded-For is dropped, so the upstream sees only the
/// connection's address in it.
fn set_forwarded_headers(
    req: &mut RequestHeader,
    https: bool,
    server: Option<std::net::SocketAddr>,
    peer: &str,
) -> Result<()> {
    let trusted = crate::plugins::redirect::TRUSTED_ADDRESSES
        .get()
        .map(|t| t.matches(peer));
    let keep = |req: &RequestHeader, name: &'static str| {
        trusted == Some(true) && req.headers.get(name).is_some_and(|v| !v.is_empty())
    };
    if trusted == Some(false) {
        req.remove_header("x-forwarded-for");
    }
    // RFC 7239 allows the list to span multiple header fields.
    if !keep(req, "forwarded") {
        req.remove_header("forwarded");
    }
    if !keep(req, "x-forwarded-proto") {
        req.insert_header("x-forwarded-proto", if https { "https" } else { "http" })?;
    }
    let keep_host = keep(req, "x-forwarded-host");
    let keep_port = keep(req, "x-forwarded-port");
    if keep_host && keep_port {
        return Ok(());
    }
    let host = req
        .headers
        .get("host")
        .and_then(|h| h.to_str().ok())
        .filter(|h| !h.is_empty())
        .map(str::to_string)
        .or_else(|| req.uri.host().map(str::to_string))
        .unwrap_or_default();
    let port = host
        .rsplit_once(':')
        .map(|(_, p)| p)
        .filter(|p| !p.is_empty() && p.bytes().all(|b| b.is_ascii_digit()))
        .map(str::to_string)
        .or_else(|| server.map(|a| a.port().to_string()));
    if !keep_host {
        if host.is_empty() {
            req.remove_header("x-forwarded-host");
        } else {
            req.insert_header("x-forwarded-host", host)?;
        }
    }
    if !keep_port {
        match port {
            Some(p) => req.insert_header("x-forwarded-port", p)?,
            None => {
                req.remove_header("x-forwarded-port");
            }
        }
    }
    Ok(())
}

/// nginx's `$request_length`: the request line (`line` bytes), headers
/// and body as read.
fn request_length(session: &Session, line: usize) -> u64 {
    let req = session.req_header();
    header_bytes(line, req.headers.iter().map(|(k, v)| (k.as_str(), v.len())))
        + session.body_bytes_read() as u64
}

/// nginx's `$bytes_sent`: the response's status line, headers and body.
fn bytes_sent(session: &Session) -> u64 {
    session.response_written().map_or(0, |r| {
        let reason = r.status.canonical_reason().unwrap_or("");
        header_bytes(
            "HTTP/1.1 200 ".len() + reason.len(),
            r.headers.iter().map(|(k, v)| (k.as_str(), v.len())),
        )
    }) + session.body_bytes_sent() as u64
}

/// The request line's length, as `$request_length` counts it.
fn request_line_len(req: &RequestHeader) -> usize {
    let (method, version) = (req.method.as_str(), version_name(req.version));
    method.len() + 1 + req.uri.to_string().len() + 1 + version.len()
}

/// Access records and error summaries keep the client's original path.
fn logged_target(req: &RequestHeader, ctx: &Ctx) -> String {
    let mut cleaned;
    let req = if ctx.route.is_none() && ctx.cfg.has_plan_routes && req.uri.query().is_some() {
        cleaned = req.clone();
        crate::plans::call::strip_defaults(&mut cleaned);
        &cleaned
    } else {
        req
    };
    match req.uri.path_and_query() {
        Some(pq) => without_query_args(pq.as_str(), &ctx.plugin.remove_query_args),
        None => without_query_args(&req.uri.to_string(), &ctx.plugin.remove_query_args),
    }
}

/// What the loggers know of a served request.
fn served(session: &Session, ctx: &mut Ctx) -> observability::Served {
    let req = session.req_header();
    let resp = session.response_written();
    let since = |d: Option<Duration>| d.map(|d| d.as_secs_f64());
    let request_line = format!("{} {} {}", req.method, req.uri, version_name(req.version));
    let request_length = request_length(session, request_line.len());
    let body_bytes_sent = session.body_bytes_sent() as u64;
    let bytes_sent = bytes_sent(session);
    let request_headers = match ctx.upstream_headers.take() {
        Some(mut h) => {
            h.remove("x-forwarded-for");
            h.remove("x-real-ip");
            h
        }
        None => edited_headers(&req.headers, &ctx.plugin),
    };
    let inet = |a: Option<&pingora::protocols::l4::socket::SocketAddr>| {
        a.and_then(|a| a.as_inet().copied())
    };
    let server = inet(session.server_addr());
    observability::Served {
        status: resp.map_or(0, |r| r.status.as_u16()),
        response_headers: resp.map(|r| r.headers.clone()).unwrap_or_default(),
        request_headers,
        bytes_sent,
        body_bytes_sent,
        request_length,
        upstream_addr: ctx.node.as_ref().and_then(|_| ctx.upstream_addr.clone()),
        upstream_connect_time: since(ctx.upstream_connect),
        upstream_header_time: since(ctx.upstream_header),
        upstream_response_time: since(ctx.upstream_done.or(ctx.upstream_header)),
        start: ctx.started_at,
        request_time: ctx.started.elapsed().as_secs_f64(),
        request_line,
        protocol: version_name(req.version).to_string(),
        server_addr: server.map(|a| a.ip().to_string()).unwrap_or_default(),
        server_port: server.map_or(0, |a| a.port()),
        remote_port: inet(session.client_addr()).map(|a| a.port()),
        stream: None,
    }
}

/// What the log store keeps of a request.
fn access_record(
    session: &Session,
    ctx: &Ctx,
    served: &observability::Served,
) -> crate::logstore::Record {
    use crate::logstore::{record::traceparent, Record};
    let req = session.req_header();
    let header = |name: &str| {
        if observability::hidden_header(&ctx.plugin, name) {
            return None;
        }
        req.headers
            .get(name)
            .and_then(|v| v.to_str().ok())
            .map(str::to_string)
    };
    let route = ctx.route.map(|i| &ctx.cfg.routes[i]);
    let (trace_id, span_id) = match &ctx.plugin.span {
        Some(span) => (Some(span.trace_id.clone()), Some(span.span_id.clone())),
        None => header("traceparent")
            .and_then(|v| traceparent(&v))
            .map_or((None, None), |(t, s)| (Some(t), Some(s))),
    };
    let time_ns = Record::nanos(served.start);
    Record {
        time_ns,
        id: Record::new_id(time_ns),
        kind: "http".into(),
        route_id: route.map(|r| r.id.clone()),
        service_id: route.and_then(|r| r.service_id.clone()),
        consumer: ctx.plugin.consumer_name().map(str::to_string),
        method: Some(req.method.to_string()),
        host: (!ctx.norm_host.is_empty() && !observability::hidden_header(&ctx.plugin, "host"))
            .then(|| ctx.norm_host.clone()),
        uri: Some(logged_target(req, ctx)),
        status: served.status,
        client_ip: ctx.client_ip.clone(),
        protocol: served.protocol.clone(),
        upstream_addr: served.upstream_addr.clone(),
        upstream_status: ctx.plugin.upstream_status,
        latency_ms: served.request_time * 1000.0,
        upstream_latency_ms: served.upstream_response_time.map(|t| t * 1000.0),
        request_bytes: served.request_length,
        response_bytes: served.bytes_sent,
        user_agent: header("user-agent"),
        trace_id,
        span_id,
        waf_profile: ctx.waf_outcome.as_ref().map(|w| w.profile.clone()),
        waf_verdict: ctx.waf_outcome.as_ref().map(|w| w.verdict.to_string()),
        waf_rules: ctx.waf_outcome.as_ref().and_then(|w| w.rules.clone()),
        callouts: (!ctx.plugin.callouts.is_empty())
            .then(|| serde_json::to_string(&ctx.plugin.callouts).ok())
            .flatten(),
        plan: ctx.plan_decision.as_ref().map(|d| d.json()),
    }
}

/// The consumer label of the HTTP families. A call admitted under a plan
/// has its subscription as consumer, which is unbounded: no label.
fn http_consumer_label(p: &crate::plugins::PluginCtx) -> &str {
    if p.plan.is_some() {
        return "";
    }
    crate::metrics::consumer_label(p.consumer_name())
}

/// Answers with a reply produced by a plugin or the gateway. The response
/// phases of the request's plugins run on it, as on a proxied response.
async fn send_reply(session: &mut Session, reply: Reply, ctx: &mut Ctx) -> Result<()> {
    let mut h = ResponseHeader::build(reply.status, Some(reply.headers.len() + 4))?;
    for (k, v) in &reply.headers {
        h.append_header(k.clone(), v.as_str())?;
    }
    apply_response_headers(&mut h, &ctx.plugin)?;
    h.insert_header("server", SERVER)?;
    let mut body = match ctx.plugin.reply_body.take() {
        Some(b) => b.to_vec(),
        None => reply.body.into_bytes(),
    };
    {
        let info = request_info(
            session.req_header(),
            &ctx.cfg,
            ctx.route,
            &ctx.path,
            &ctx.norm_host,
            &ctx.client_ip,
            ctx.https,
        );
        if let Some(filters) = pipeline::header_filters(&info, &mut h, &mut ctx.plugin).await {
            body.truncate(filters.limit());
            filters.run(&mut body, &mut ctx.plugin);
        }
        if let Some(web) = ctx.plugin.grpc_web.as_deref().filter(|w| w.active()) {
            body = web.whole(&body);
        }
        note_response_encoding(&mut ctx.plugin, &h);
        capture_response_body(&mut ctx.plugin, &body);
        if let Some(level) = ctx.plugin.gzip {
            if gzip::applies(info.headers, info.http10, &h) {
                gzip::prepare(&mut h);
                body = gzip::compress(&body, level);
            }
        }
    }
    merge_vary(&mut h, &ctx.plugin.response_vary)?;
    h.remove_header("transfer-encoding");
    h.insert_header("content-length", body.len().to_string())?;
    let empty = body.is_empty();
    session.write_response_header(Box::new(h), empty).await?;
    if !empty {
        session
            .write_response_body(Some(Bytes::from(body)), true)
            .await?;
    }
    Ok(())
}

/// Sends an [`Origin`]'s response as it comes. The response phases run on
/// it; plugins that filter the body get it whole, so it is then buffered.
///
/// [`Origin`]: crate::plugins::Origin
async fn send_streamed(
    session: &mut Session,
    streamed: crate::plugins::Streamed,
    ctx: &mut Ctx,
) -> Result<()> {
    let crate::plugins::Streamed {
        status,
        headers,
        mut body,
    } = streamed;
    let mut h = ResponseHeader::build(status, Some(headers.len() + 4))?;
    for (k, v) in &headers {
        h.append_header(k.clone(), v.as_str())?;
    }
    apply_response_headers(&mut h, &ctx.plugin)?;
    h.insert_header("server", SERVER)?;
    let filters = {
        let info = request_info(
            session.req_header(),
            &ctx.cfg,
            ctx.route,
            &ctx.path,
            &ctx.norm_host,
            &ctx.client_ip,
            ctx.https,
        );
        pipeline::header_filters(&info, &mut h, &mut ctx.plugin).await
    };
    merge_vary(&mut h, &ctx.plugin.response_vary)?;
    note_response_encoding(&mut ctx.plugin, &h);
    if let Some(filters) = filters {
        let mut held = filters.hold();
        while let Some(part) = body.next(&mut ctx.plugin).await {
            match part {
                Ok(b) => held.push(&b, filters.limit()),
                Err(e) => {
                    warn!("response body: {e}");
                    break;
                }
            }
        }
        let mut whole = held.take();
        filters.run(&mut whole, &mut ctx.plugin);
        if let Some(web) = ctx.plugin.grpc_web.as_deref().filter(|w| w.active()) {
            whole = web.whole(&whole);
        }
        capture_response_body(&mut ctx.plugin, &whole);
        h.remove_header("transfer-encoding");
        h.insert_header("content-length", whole.len().to_string())?;
        let empty = whole.is_empty();
        session.write_response_header(Box::new(h), empty).await?;
        if !empty {
            session
                .write_response_body(Some(Bytes::from(whole)), true)
                .await?;
        }
        return Ok(());
    }
    h.remove_header("content-length");
    if session.req_header().version == http::Version::HTTP_11 {
        // without it Pingora ends the body by closing a kept-alive connection
        h.insert_header("transfer-encoding", "chunked")?;
    }
    session.write_response_header(Box::new(h), false).await?;
    while let Some(part) = body.next(&mut ctx.plugin).await {
        match part {
            Ok(b) if b.is_empty() => {}
            Ok(b) => {
                let b = match ctx.plugin.grpc_web.as_deref().filter(|w| w.active()) {
                    Some(web) => Bytes::from(web.chunk(&b)),
                    None => b,
                };
                capture_response_body(&mut ctx.plugin, &b);
                session.write_response_body(Some(b), false).await?;
            }
            Err(e) => {
                // the status is sent: the client sees the body end early
                warn!("response body: {e}");
                break;
            }
        }
    }
    if let Some(web) = ctx.plugin.grpc_web.as_deref().filter(|w| w.active()) {
        let tail = web.finish();
        if !tail.is_empty() {
            capture_response_body(&mut ctx.plugin, &tail);
            session
                .write_response_body(Some(tail.into()), false)
                .await?;
        }
    }
    session.write_response_body(None, true).await?;
    Ok(())
}

#[async_trait]
impl ProxyHttp for Gateway {
    type CTX = Ctx;

    fn new_ctx(&self) -> Ctx {
        Ctx {
            cfg: self.store.load_full(),
            route: None,
            plugin: PluginCtx::default(),
            node: None,
            tried: Vec::new(),
            hash_key: None,
            retry_deadline: None,
            balancer: None,
            path: String::new(),
            forward_path: None,
            host: String::new(),
            client_ip: String::new(),
            https: false,
            started: Instant::now(),
            started_at: std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map_or(0.0, |d| d.as_secs_f64()),
            upstream_started: None,
            upstream_connect: None,
            upstream_header: None,
            upstream_done: None,
            upstream_headers: None,
            upstream_addr: None,
            injected: None,
            waf: None,
            waf_outcome: None,
            plan_decision: None,
            body: None,
            gzip: None,
            mirror: None,
            replay_whole: None,
            body_replay: Replay::Untouched,
            body_bytes: 0,
            norm_host: String::new(),
        }
    }

    async fn request_filter(&self, session: &mut Session, ctx: &mut Ctx) -> Result<bool> {
        // Pingora keeps idle HTTP/1.1 connections open for good; nginx 60s
        if session.get_keepalive().is_some() {
            session.set_keepalive(Some(self.keepalive_secs));
        }
        // Transfer codings other than chunked are not implemented (nginx's
        // 501), so a body is never read two ways
        let te = session.req_header().headers.get("transfer-encoding");
        if te.is_some_and(|v| !v.as_bytes().trim_ascii().eq_ignore_ascii_case(b"chunked")) {
            session.set_keepalive(None);
            send_reply(session, Reply::status_page(501), ctx).await?;
            return Ok(true);
        }
        let req = session.req_header();
        let host_header = req
            .headers
            .get("host")
            .and_then(|h| h.to_str().ok())
            .or_else(|| req.uri.host())
            .unwrap_or_default();
        ctx.host = host_header.to_string();
        ctx.client_ip = session
            .client_addr()
            .and_then(|a| a.as_inet())
            .map(|a| a.ip().to_string())
            .unwrap_or_default();
        // Behind trusted proxies, the client they name is the client of
        // everything from here on: the route, the platform flows, the WAF,
        // the plugins and the logs
        if let Some(real) = crate::realip::REAL_IP.get() {
            if let Some(ip) = real.client(&ctx.client_ip, &session.req_header().headers) {
                let peer = std::mem::replace(&mut ctx.client_ip, ip.to_string());
                ctx.plugin.peer_ip = Some(peer);
            }
        }
        ctx.plugin.server_addr = session.server_addr().and_then(|a| a.as_inet()).copied();
        ctx.plugin.remote_port = session
            .client_addr()
            .and_then(|a| a.as_inet())
            .map(|a| a.port());
        ctx.https = session.digest().is_some_and(|d| d.ssl_digest.is_some());
        let host = normalize_host(host_header);
        ctx.norm_host = host.to_string();
        // the client's, for the WAF, before the gateway sets its own
        let first = ctx
            .cfg
            .has_waf
            .then(|| FORWARDED.map(|name| (name, session.req_header().headers.get(name).cloned())));
        // Keep the usual single values on the stack. Preserve any additional
        // lines in arrival order for each header.
        let replaced = first.as_ref().map(|values| {
            let mut originals = std::borrow::Cow::Borrowed(&values[..]);
            let headers = &session.req_header().headers;
            for (name, value) in values {
                if value.is_some() {
                    for v in headers.get_all(*name).iter().skip(1) {
                        originals.to_mut().push((*name, Some(v.clone())));
                    }
                }
            }
            originals
        });
        set_forwarded_headers(
            session.req_header_mut(),
            ctx.https,
            ctx.plugin.server_addr,
            hop(ctx),
        )?;
        let req = session.req_header();
        let Some(normalized) = crate::uri::normalize(req.uri.path()) else {
            send_reply(session, Reply::status_page(400), ctx).await?;
            return Ok(true);
        };
        ctx.path = normalized.uri;
        ctx.forward_path = normalized.forward;
        if ctx.https {
            ctx.plugin.tls = session
                .digest()
                .and_then(|d| d.ssl_digest.as_ref())
                .and_then(|d| d.extension.get::<ClientTls>())
                .cloned();
            let raw = session.req_header().uri.path();
            if let Some(status) =
                mtls_refusal(ctx.plugin.tls.as_ref(), &ctx.cfg.tls, &host, &ctx.path, raw)
            {
                send_reply(session, Reply::status_page(status), ctx).await?;
                return Ok(true);
            }
        }
        let cfg = ctx.cfg.clone();
        let routing = request_info(
            session.req_header(),
            &cfg,
            None,
            &ctx.path,
            &host,
            &ctx.client_ip,
            ctx.https,
        );
        // A POST carrying its GraphQL operation in the body: the body is read
        // before the first route that may match on the operation is looked at
        let graphql = cfg.has_graphql && crate::graphql::wants_body(&routing);
        if graphql {
            let first = cfg
                .router
                .match_where(&host, routing.path, routing.method, |i| {
                    let r = &cfg.routes[i];
                    r.graphql || r.accepts(&routing, &ctx.plugin)
                });
            if first.is_some_and(|f| cfg.routes[f.index].graphql) {
                read_graphql_body(session, ctx).await?;
            }
        }
        let routing = request_info(
            session.req_header(),
            &cfg,
            None,
            &ctx.path,
            &host,
            &ctx.client_ip,
            ctx.https,
        );
        let found = cfg
            .router
            .match_where(&host, routing.path, routing.method, |i| {
                cfg.routes[i].accepts(&routing, &ctx.plugin)
            });
        let Some(found) = found else {
            send_reply(session, Reply::error(404, "404 Route Not Found"), ctx).await?;
            return Ok(true);
        };
        let index = found.index;
        ctx.route = Some(index);
        ctx.plugin.uri_params = found.params;
        ctx.plugin.route_uri = Some(found.uri);
        let route = &cfg.routes[index];
        if route.invalid_binding {
            crate::plans::call::strip_defaults(session.req_header_mut());
            let d = crate::plans::call::Decision::unavailable(&cfg.access, None, "invalid_binding");
            d.count();
            ctx.plan_decision = Some(d);
            send_reply(session, Reply::status_page(503), ctx).await?;
            return Ok(true);
        }
        // A route of an adhered API: the plans decide the call before the
        // WAF, the platform flows and the plugins, and its credential is
        // removed whatever they decide. A preflight is answered here, by
        // the route's cors plugin or bare: it never reaches the upstream.
        let mut plan_preflight = false;
        if let Some(binding) = &route.plan {
            let now = crate::plans::wall_ms();
            let decision = crate::plans::call::gate(
                &cfg.access,
                binding,
                session.req_header_mut(),
                &ctx.path,
                now,
            );
            let recorded = if route.error.is_some() {
                crate::plans::call::Decision::unavailable(&cfg.access, Some(binding), "route_error")
            } else {
                crate::plans::call::Decision::of(&cfg.access, binding, &decision)
            };
            recorded.count();
            ctx.plan_decision = Some(recorded);
            if route.error.is_some() {
                send_reply(session, Reply::status_page(503), ctx).await?;
                return Ok(true);
            }
            match decision {
                crate::plans::call::Gate::Selected(s) => {
                    crate::plans::call::admit(&mut ctx.plugin, s)
                }
                crate::plans::call::Gate::Preflight => plan_preflight = true,
                crate::plans::call::Gate::Refused(r) => {
                    send_reply(session, crate::plans::call::reply(r.status), ctx).await?;
                    return Ok(true);
                }
            }
        }
        if graphql && ctx.plugin.request_body.is_none() {
            let routing = request_info(
                session.req_header(),
                &cfg,
                Some(index),
                &ctx.path,
                &host,
                &ctx.client_ip,
                ctx.https,
            );
            if cfg.flows_match_graphql(&routing) {
                read_graphql_body(session, ctx).await?;
            }
        }
        // The platform flows of this request, chosen once: they decide, with
        // the route, whether the body is read, then run.
        let routing = request_info(
            session.req_header(),
            &cfg,
            Some(index),
            &ctx.path,
            &host,
            &ctx.client_ip,
            ctx.https,
        );
        let flows = cfg.flows_for(&routing, &ctx.plugin);
        // The WAF profile bound to the request, if any, inspects it before
        // any plugin, as the client sent it
        if let Some(waf) = cfg.waf(route, &flows) {
            let inet = |a: Option<&pingora::protocols::l4::socket::SocketAddr>| {
                a.and_then(|a| a.as_inet().copied())
            };
            let req = session.req_header();
            let inspection = waf.begin(&crate::waf::Request {
                method: req.method.as_str(),
                // as sent: an absolute URI keeps its scheme and host
                uri: &req.uri.to_string(),
                version: req.version,
                headers: &req.headers,
                replaced: replaced.as_deref().unwrap_or_default(),
                client: client_for_waf(&ctx.client_ip, inet(session.client_addr())),
                server: inet(session.server_addr()),
            });
            ctx.waf = Some(inspection);
            if waf_stopped(session, ctx).await? {
                return Ok(true);
            }
        }
        // The WAF reads the body when there is one, the plugins when they
        // need it: once, as much as the larger limit
        let waf_limit = ctx
            .waf
            .as_ref()
            .and_then(|i| i.body_limit())
            .filter(|_| has_body(session.req_header()));
        // and the GraphQL variables, when a plugin may read them
        let graphql_limit =
            (graphql && cfg.graphql_body(route, &flows)).then_some(crate::graphql::MAX_SIZE);
        let limit = [cfg.body_limit(route, &flows), waf_limit, graphql_limit]
            .into_iter()
            .flatten()
            .max();
        // (unless it was read for the routes or flows)
        if let Some(limit) = limit.filter(|_| ctx.plugin.request_body.is_none()) {
            let (body, replay) = read_body(session, limit).await?;
            keep_body(ctx, body, replay);
        }
        if let Some(inspection) = ctx.waf.as_mut() {
            let body = ctx.plugin.request_body.as_ref().map(|b| &b.data[..]);
            inspection.body(body.unwrap_or_default());
            if waf_stopped(session, ctx).await? {
                return Ok(true);
            }
        }
        let req = session.req_header();
        let info = RequestInfo {
            method: req.method.as_str(),
            path: &ctx.path,
            query: req.uri.query(),
            host: &host,
            headers: &req.headers,
            client_ip: &ctx.client_ip,
            https: ctx.https,
            http10: req.version < http::Version::HTTP_11,
            route_id: &route.id,
            service_id: route.service_id.as_deref(),
        };
        ctx.plugin.config = Some(cfg.clone());
        let outcome = pipeline::run(&cfg, route, &flows, &info, &mut ctx.plugin).await;
        // as APISIX's balancer phase: the variables as the plugins left them
        ctx.hash_key = ctx
            .plugin
            .upstream
            .as_ref()
            .or(route.balancer.as_ref())
            .and_then(|b| b.hash_key(&info, &ctx.plugin));
        if let Some(ip) = &ctx.plugin.client_ip {
            ctx.client_ip = ip.clone();
        }
        if !ctx.plugin.delay.is_zero() {
            tokio::time::sleep(ctx.plugin.delay).await;
        }
        if let Err(reply) = outcome {
            send_reply(session, reply, ctx).await?;
            return Ok(true);
        }
        if plan_preflight {
            send_reply(session, Reply::status_page(204), ctx).await?;
            return Ok(true);
        }
        if let Some(origin) = ctx.plugin.origin.take() {
            // a plugin answers in place of the upstream
            let info = request_info(
                session.req_header(),
                &ctx.cfg,
                ctx.route,
                &ctx.path,
                &ctx.norm_host,
                &ctx.client_ip,
                ctx.https,
            );
            let answer = origin.respond(&info, &mut ctx.plugin).await;
            match answer {
                Ok(streamed) => send_streamed(session, streamed, ctx).await?,
                Err(reply) => send_reply(session, reply, ctx).await?,
            }
            return Ok(true);
        }
        if ctx.plugin.upstream.is_none() && route.balancer.is_none() {
            // an ai-proxy route whose plugin did not run (`_meta.filter`)
            warn!("route {}: no upstream and no plugin answered", route.id);
            send_reply(session, Reply::status_page(503), ctx).await?;
            return Ok(true);
        }
        if ctx.body_replay == Replay::Lost {
            // read for the plugins, past what can be sent on
            warn!(
                "route {}: request body without Content-Length over {REPLAY_LIMIT} bytes, \
                 or over the plugins' limit, on a route whose plugins read it",
                route.id
            );
            send_reply(session, Reply::status_page(413), ctx).await?;
            return Ok(true);
        }
        if let Some(url) = ctx.plugin.mirror.take() {
            // the plugins let the request through: it is copied (nginx's
            // mirror runs after the access phase)
            let p = &ctx.plugin;
            let read = p
                .upstream_body
                .as_deref()
                .or(p.request_body.as_ref().map(|b| &b.data[..]));
            let no_body = read.is_none() && session.is_body_empty();
            ctx.mirror = Some(mirror::Pending::new(url, read, no_body));
        }
        if ctx.plugin.upstream_body.is_some() && session.is_body_empty() {
            ctx.injected = Some(crate::inject::wrap(session));
        }
        Ok(false)
    }

    async fn upstream_peer(&self, _session: &mut Session, ctx: &mut Ctx) -> Result<Box<HttpPeer>> {
        let route = &ctx.cfg.routes[ctx.route.expect("routed")];
        let balancer = match &ctx.plugin.upstream {
            Some(b) => b.clone(),
            None => route.balancer.clone().expect("checked in request_filter"),
        };
        if !ctx.tried.is_empty() && ctx.retry_deadline.is_some_and(|d| Instant::now() > d) {
            warn!(
                "route {}: proxy retry timeout after {} tries",
                route.id,
                ctx.tried.len()
            );
            return Err(Error::explain(
                ErrorType::HTTPStatus(502),
                "proxy retry timeout",
            ));
        }
        // a single node is retried as is; others are not tried twice
        let exclude: &[Node] = if balancer.node_count() > 1 {
            &ctx.tried
        } else {
            &[]
        };
        let Some(node) = balancer.pick_keyed(ctx.hash_key.as_deref(), exclude) else {
            return Err(Error::explain(
                ErrorType::HTTPStatus(502),
                "all upstream servers tried",
            ));
        };
        if ctx.tried.is_empty() && balancer.retries > 0 {
            ctx.retry_deadline = balancer.retry_timeout.map(|t| Instant::now() + t);
        }
        ctx.tried.push(node.clone());
        // Resolve here, never inside HttpPeer::new: that would block the thread.
        let addr = match self.dns.resolve(&node.host, node.port).await {
            Ok(addr) => addr,
            Err(e) => {
                warn!("route {}: cannot resolve {}: {e}", route.id, node.host);
                return Err(Error::explain(
                    ErrorType::HTTPStatus(503),
                    "upstream name resolution failed",
                ));
            }
        };
        let mut peer = HttpPeer::new(addr, balancer.tls, node.host.clone());
        if balancer.grpc {
            // h2c without TLS (no ALPN to ask), h2 by ALPN with it
            peer.options.alpn = ALPN::H2;
        }
        peer.options.verify_cert = balancer.verify;
        peer.options.verify_hostname = balancer.verify;
        if upstream_tls::checked_address(balancer.tls, balancer.verify, &node.host).is_some() {
            // the address is checked against the IP SANs once connected
            peer.options.verify_hostname = false;
            peer.options.upstream_tls_handshake_complete_hook = Some(upstream_tls::keep_ip_sans());
        }
        // nginx gives up on a silent upstream after 60 s by default
        let or_default = |t: Option<Duration>| t.or(Some(self.upstream_timeout));
        peer.options.connection_timeout = or_default(balancer.timeouts.connect);
        peer.options.write_timeout = or_default(balancer.timeouts.send);
        peer.options.read_timeout = or_default(balancer.timeouts.read);
        ctx.node = Some(node);
        ctx.balancer = Some(balancer);
        ctx.upstream_addr = Some(addr.to_string());
        ctx.upstream_started = Some(Instant::now());
        Ok(Box::new(peer))
    }

    fn fail_to_connect(
        &self,
        _session: &mut Session,
        _peer: &HttpPeer,
        ctx: &mut Ctx,
        mut e: Box<Error>,
    ) -> Box<Error> {
        let (Some(balancer), Some(node)) = (&ctx.balancer, &ctx.node) else {
            return e;
        };
        let within = ctx.retry_deadline.is_none_or(|d| Instant::now() <= d);
        if ctx.tried.len() <= balancer.retries && within {
            // as APISIX, the failure is counted when the next node is picked
            let outcome = if matches!(e.etype(), ErrorType::ConnectTimedout) {
                health::Outcome::Timeout
            } else {
                health::Outcome::TcpFailure
            };
            balancer.report(node, outcome);
            e.set_retry(true);
        }
        e
    }

    async fn connected_to_upstream(
        &self,
        _session: &mut Session,
        _reused: bool,
        _peer: &HttpPeer,
        #[cfg(unix)] _fd: std::os::unix::io::RawFd,
        #[cfg(windows)] _sock: std::os::windows::io::RawSocket,
        digest: Option<&pingora::protocols::Digest>,
        ctx: &mut Ctx,
    ) -> Result<()> {
        ctx.upstream_connect = ctx.upstream_started.map(|t| t.elapsed());
        let (Some(balancer), Some(node)) = (&ctx.balancer, &ctx.node) else {
            return Ok(());
        };
        // checked on every request, the connection reused or not
        use pingora::ErrorSource;
        if let Some(address) =
            upstream_tls::checked_address(balancer.tls, balancer.verify, &node.host)
        {
            if !upstream_tls::valid_for(digest, address) {
                warn!(
                    "route {}: upstream certificate of {address}:{} not valid for its address",
                    ctx.route
                        .map(|r| ctx.cfg.routes[r].id.as_str())
                        .unwrap_or_default(),
                    node.port
                );
                // as Pingora's refusal of a certificate in the handshake
                return Err(Error::create(
                    ErrorType::InvalidCert,
                    ErrorSource::Upstream,
                    Some("upstream certificate not valid for the node's address".into()),
                    None,
                ));
            }
        }
        Ok(())
    }

    async fn upstream_request_filter(
        &self,
        session: &mut Session,
        up: &mut RequestHeader,
        ctx: &mut Ctx,
    ) -> Result<()> {
        let route = &ctx.cfg.routes[ctx.route.expect("routed")];
        let balancer = ctx.balancer.as_ref().expect("set in upstream_peer");
        let p = &ctx.plugin;

        if let Some(m) = &p.upstream_method {
            if let Ok(method) = m.parse() {
                up.set_method(method);
            }
        }
        if let Some(path) = &ctx.forward_path {
            // a dot segment was resolved: the upstream gets the resolved path
            let uri = match up.uri.query() {
                Some(q) => format!("{path}?{q}"),
                None => path.clone(),
            };
            match uri.parse() {
                Ok(u) => up.set_uri(u),
                Err(e) => warn!("route {}: invalid normalized uri: {e}", route.id),
            }
        }
        if p.upstream_uri.is_some() || p.upstream_args.is_some() || !p.remove_query_args.is_empty()
        {
            let current = up.uri.to_string();
            let mut uri = p.upstream_uri.clone().unwrap_or(current);
            if let Some(args) = &p.upstream_args {
                uri = with_query(&uri, args);
            }
            let uri = without_query_args(&uri, &p.remove_query_args);
            match uri.parse() {
                Ok(u) => up.set_uri(u),
                Err(e) => warn!("route {}: invalid rewritten uri: {e}", route.id),
            }
        }

        let host = match (&p.upstream_host, &balancer.pass_host, &ctx.node) {
            (Some(h), _, _) => Some(h.clone()),
            (None, PassHost::Pass, _) => None,
            (None, PassHost::Node, Some(n)) => Some(match n.port {
                80 | 443 => n.host.clone(),
                port => format!("{}:{port}", n.host),
            }),
            (None, PassHost::Rewrite(h), _) => Some(h.clone()),
            (None, PassHost::Node, None) => None,
        };
        if let Some(h) = host {
            up.insert_header("host", h)?;
        }

        if balancer.grpc {
            // APISIX's @grpc_pass sets these three and none of proxy_pass's
            // forwarding headers
            up.insert_header("content-type", "application/grpc")?;
            up.insert_header("te", "trailers")?;
        } else {
            let mut xff = String::new();
            for part in up.headers.get_all("x-forwarded-for") {
                if let Ok(value) = part.to_str() {
                    if !value.is_empty() {
                        xff.push_str(value);
                        xff.push_str(", ");
                    }
                }
                // without --real-ip-header, the first line only, as before
                if crate::realip::REAL_IP.get().is_none() {
                    break;
                }
            }
            xff.push_str(hop(ctx));
            up.insert_header("x-forwarded-for", xff)?;
            up.insert_header("x-real-ip", ctx.client_ip.as_str())?;
            // X-Forwarded-Proto, -Host and -Port go as set_forwarded_headers
            // left them in the request (a trusted proxy's kept)
        }

        // Never trust a consumer identity sent by the client. (APISIX only
        // clears these on routes with an auth plugin.)
        for h in CONSUMER_HEADERS {
            up.remove_header(h);
        }
        if let Some(c) = &p.consumer {
            up.insert_header(CONSUMER_HEADERS[0], c.username.as_str())?;
            if let Some(id) = &c.custom_id {
                up.insert_header(CONSUMER_HEADERS[2], id.as_str())?;
            }
        }
        for name in &p.remove_headers {
            up.remove_header(name.as_str());
        }
        for (k, v) in &p.set_headers {
            up.insert_header(k.clone(), v.as_str())?;
        }
        for (k, v) in &p.add_headers {
            up.append_header(k.clone(), v.as_str())?;
        }
        if !route.websocket {
            without_upgrade(up);
        }
        if let Some(body) = &p.upstream_body {
            up.remove_header("transfer-encoding");
            up.insert_header("content-length", body.len().to_string())?;
        }
        if !ctx.plugin.responders.is_empty() {
            ctx.upstream_headers = Some(up.headers.clone());
        }
        let grpc_copy = ctx.mirror.is_some() && ctx.balancer.as_ref().is_some_and(|b| b.grpc);
        // a gRPC call is copied to the same path and query (APISIX's
        // $upstream_mirror_grpc_path, with nginx's rewrite keeping the
        // arguments), with the request's headers: not the content-type and
        // TE the gateway sets for the gRPC upstream, unless the request
        // (as the plugins left it) had them
        let (grpc, copy_headers) = if grpc_copy {
            let mut h = up.headers.clone();
            let client = &session.req_header().headers;
            let p = &ctx.plugin;
            let set = |name: &str| {
                p.set_headers
                    .iter()
                    .chain(&p.add_headers)
                    .any(|(k, _)| k.eq_ignore_ascii_case(name))
            };
            let removed = |name: &str| {
                p.remove_headers
                    .iter()
                    .any(|k| k.eq_ignore_ascii_case(name))
            };
            if !set("content-type")
                && (removed("content-type") || !client.contains_key("content-type"))
            {
                h.remove("content-type");
            }
            if client.get("te").and_then(|v| v.to_str().ok()) != Some("trailers") {
                h.remove("te");
            }
            let path = up.uri.path_and_query().map_or("/", |pq| pq.as_str());
            (Some(path.to_string()), Some(h))
        } else {
            (None, None)
        };
        if let Some(m) = ctx.mirror.as_mut() {
            let headers = copy_headers.as_ref().unwrap_or(&up.headers);
            if !m.set_request(&up.method, headers, grpc.as_deref()) {
                ctx.mirror = None;
            } else if m.ready() {
                ctx.mirror.take().expect("checked").send();
            }
        }
        Ok(())
    }

    async fn request_body_filter(
        &self,
        _session: &mut Session,
        body: &mut Option<Bytes>,
        end_of_stream: bool,
        ctx: &mut Ctx,
    ) -> Result<()> {
        if let Some(whole) = ctx.replay_whole.take() {
            // Pingora's replay of the last bytes: the body read whole
            *body = Some(whole);
        }
        let keep = ctx.plugin.capture_request_body;
        if let (true, Some(chunk)) = (keep > ctx.plugin.captured_request_body.len(), body.as_ref())
        {
            let room = keep - ctx.plugin.captured_request_body.len();
            ctx.plugin
                .captured_request_body
                .extend_from_slice(&chunk[..chunk.len().min(room)]);
        }
        if let Some(m) = ctx.mirror.as_mut().filter(|m| m.collecting()) {
            if !m.push(body.as_deref().unwrap_or_default()) {
                warn!(
                    "proxy-mirror: request body over {} bytes, not copied",
                    mirror::BODY_LIMIT
                );
                ctx.mirror = None;
            } else if end_of_stream {
                m.finish_body();
                if m.ready() {
                    ctx.mirror.take().expect("checked").send();
                }
            }
        }
        if let Some(replacement) = ctx.plugin.upstream_body.take() {
            // The whole body was read before proxying: this is its replay.
            *body = Some(replacement);
            return Ok(());
        }
        if let (Some(max), Some(chunk)) = (ctx.plugin.client_max_body_size, body.as_ref()) {
            ctx.body_bytes += chunk.len() as u64;
            if max > 0 && ctx.body_bytes > max {
                return Error::e_explain(
                    ErrorType::HTTPStatus(413),
                    "client-control max_body_size",
                );
            }
        }
        Ok(())
    }

    fn request_summary(&self, session: &Session, ctx: &Ctx) -> String {
        let hide_host = observability::hidden_header(&ctx.plugin, "host");
        if ctx.route.is_none() && ctx.cfg.has_plan_routes {
            // The request may have failed before the header was read.
            return "request before route selection".to_string();
        }
        if ctx.plugin.remove_query_args.is_empty() && !hide_host {
            return session.as_ref().request_summary();
        }
        let req = session.req_header();
        let host = if hide_host { "-" } else { &ctx.norm_host };
        format!("{} {}, Host: {}", req.method, logged_target(req, ctx), host)
    }

    /// A client that hung up is logged at info, as nginx logs "client
    /// prematurely closed connection": routine, e.g. nginx's `mirror` reads
    /// a mirrored response's headers only, then closes.
    fn suppress_error_log(&self, session: &Session, ctx: &Ctx, e: &pingora::Error) -> bool {
        if !client_went_away(e) {
            return false;
        }
        log::info!(
            "client closed the connection: {e}, {}",
            self.request_summary(session, ctx)
        );
        true
    }

    async fn fail_to_proxy(
        &self,
        session: &mut Session,
        e: &pingora::Error,
        ctx: &mut Ctx,
    ) -> pingora::proxy::FailToProxy {
        use pingora::ErrorSource;
        let code = match e.etype() {
            ErrorType::HTTPStatus(code) => *code,
            ErrorType::ConnectTimedout | ErrorType::ReadTimedout | ErrorType::WriteTimedout
                if e.esource() == &ErrorSource::Upstream =>
            {
                504
            }
            _ if client_went_away(e) => 0,
            _ => match e.esource() {
                ErrorSource::Upstream => 502,
                ErrorSource::Downstream => 400,
                ErrorSource::Internal | ErrorSource::Unset => 500,
            },
        };
        if code > 0 && session.response_written().is_none() {
            // An error page, like nginx's, through the response phases.
            if let Err(err) = send_reply(session, Reply::status_page(code), ctx).await {
                warn!("cannot send the error response: {err}");
            }
        }
        pingora::proxy::FailToProxy {
            error_code: code,
            can_reuse_downstream: false,
        }
    }

    async fn response_filter(
        &self,
        session: &mut Session,
        resp: &mut ResponseHeader,
        ctx: &mut Ctx,
    ) -> Result<()> {
        ctx.plugin.upstream_status = Some(resp.status.as_u16());
        ctx.upstream_header = ctx.upstream_started.map(|t| t.elapsed());
        if let Some(inspection) = ctx.waf.as_mut() {
            inspection.response_headers(resp.status.as_u16(), resp.version, &resp.headers);
        }
        crate::plugins::cache::proxy_cache::upstream_response(&mut ctx.plugin, resp);
        resp.insert_header("server", SERVER)?;
        apply_response_headers(resp, &ctx.plugin)?;
        let info = request_info(
            session.req_header(),
            &ctx.cfg,
            ctx.route,
            &ctx.path,
            &ctx.norm_host,
            &ctx.client_ip,
            ctx.https,
        );
        if let Some(filters) = pipeline::header_filters(&info, resp, &mut ctx.plugin).await {
            // The body changes: its length is known only once filtered.
            resp.remove_header("content-length");
            resp.insert_header("transfer-encoding", "chunked")?;
            let held = filters.hold();
            ctx.body = Some((filters, held));
        } else if ctx.plugin.grpc_web.as_deref().is_some_and(|w| w.active()) {
            // gRPC-Web adds the trailer frame: the length is not the upstream's
            resp.remove_header("content-length");
            resp.insert_header("transfer-encoding", "chunked")?;
        }
        note_response_encoding(&mut ctx.plugin, resp);
        if let Some(level) = ctx.plugin.gzip {
            if gzip::applies(info.headers, info.http10, resp) {
                gzip::prepare(resp);
                if resp.headers.get("transfer-encoding").is_none() {
                    resp.insert_header("transfer-encoding", "chunked")?;
                }
                ctx.gzip = Some(Gzip::new(level));
            }
        }
        merge_vary(resp, &ctx.plugin.response_vary)
    }

    fn response_body_filter(
        &self,
        _session: &mut Session,
        body: &mut Option<Bytes>,
        end_of_stream: bool,
        ctx: &mut Ctx,
    ) -> Result<Option<Duration>> {
        if let Some(chunk) = body.as_ref() {
            crate::plugins::cache::proxy_cache::capture_upstream(&mut ctx.plugin, chunk);
        }
        if let Some(inspection) = ctx.waf.as_mut() {
            if let Some(chunk) = body.as_ref() {
                inspection.response_chunk(chunk);
            }
            if end_of_stream {
                inspection.response_end();
            }
        }
        if end_of_stream {
            crate::plugins::cache::proxy_cache::upstream_ended(&mut ctx.plugin);
        }
        if let Some((filters, buf)) = ctx.body.as_mut() {
            if let Some(chunk) = body.take() {
                buf.push(&chunk, filters.limit());
            }
            if end_of_stream {
                let (filters, held) = ctx.body.take().expect("checked above");
                let mut buf = held.take();
                filters.run(&mut buf, &mut ctx.plugin);
                *body = Some(Bytes::from(buf));
            }
        }
        if let Some(web) = ctx.plugin.grpc_web.as_deref().filter(|w| w.active()) {
            // gRPC-Web: messages in the client's encoding, then the trailers
            let mut out = body.take().map(|c| web.chunk(&c)).unwrap_or_default();
            if end_of_stream {
                out.extend_from_slice(&web.finish());
            }
            *body = (!out.is_empty()).then(|| Bytes::from(out));
        }
        if let Some(chunk) = body.as_ref() {
            capture_response_body(&mut ctx.plugin, chunk);
        }
        if end_of_stream {
            ctx.upstream_done = ctx.upstream_started.map(|t| t.elapsed());
        }
        // compression comes after the plugins' body filters, as in nginx
        if let Some(enc) = ctx.gzip.as_mut() {
            let mut out = body
                .take()
                .map(|chunk| enc.push(&chunk))
                .unwrap_or_default();
            if end_of_stream {
                let tail = ctx.gzip.take().expect("checked above").finish();
                out = [out, tail].concat().into();
            }
            // an empty chunk would end a chunked body early
            *body = (!out.is_empty()).then_some(out);
        }
        Ok(None)
    }

    /// An answer with trailers (gRPC) ends with them rather than with a last
    /// body chunk: a body held for the plugins' filters, being compressed,
    /// or translated to gRPC-Web, is finished here and sent in their place.
    async fn response_trailer_filter(
        &self,
        session: &mut Session,
        trailers: &mut http::HeaderMap,
        ctx: &mut Ctx,
    ) -> Result<Option<Bytes>> {
        let web = match ctx.plugin.grpc_web.as_deref_mut().filter(|w| w.active()) {
            Some(w) => {
                // gRPC-Web carries the trailers in the body
                w.trailers(trailers);
                true
            }
            None => false,
        };
        let pending = web || ctx.body.is_some() || ctx.gzip.is_some();
        let mut body = None;
        self.response_body_filter(session, &mut body, true, ctx)?;
        Ok(pending.then(|| body.unwrap_or_default()))
    }

    async fn logging(&self, session: &mut Session, e: Option<&pingora::Error>, ctx: &mut Ctx) {
        if let Some(inspection) = ctx.waf.take() {
            ctx.waf_outcome = Some(waf_done(inspection, ctx.route_label()));
        }
        if let Some(slot) = ctx.injected.take() {
            crate::inject::unwrap(session, &slot, e.is_some());
        }
        let written = session.response_written().map(|r| r.status.as_u16());
        if ctx.plugin.upstream_status.is_none() && ctx.node.is_some() && e.is_some() {
            // the upstream could not be reached or did not answer in time
            ctx.plugin.upstream_status = Some(written.unwrap_or(0));
        }
        let status = logged_status(written, e);
        if let (Some(b), Some(node)) = (&ctx.balancer, &ctx.node) {
            if b.passive() && status > 0 {
                b.report(node, health::Outcome::Status(Some(status)));
            }
        }
        let store = crate::logstore::enabled();
        if store && ctx.plugin.responders.is_empty() {
            let mut served = served(session, ctx);
            served.status = status;
            crate::logstore::record(access_record(session, ctx, &served));
        } else if !ctx.plugin.responders.is_empty() {
            ctx.plugin.response_failed = e.is_some();
            let mut served = served(session, ctx);
            served.status = status;
            ctx.plugin.served = Some(Box::new(served));
            let info = request_info(
                session.req_header(),
                &ctx.cfg,
                ctx.route,
                &ctx.path,
                &ctx.norm_host,
                &ctx.client_ip,
                ctx.https,
            );
            pipeline::log(&info, &mut ctx.plugin);
            // after the log phase: what its callouts sent is in the record
            if store {
                let served = ctx.plugin.served.take().expect("set above");
                crate::logstore::record(access_record(session, ctx, &served));
                ctx.plugin.served = Some(served);
            }
        }
        let route = ctx.route_label();
        let m = metrics();
        let code = status.to_string();
        let elapsed = ctx.started.elapsed().as_secs_f64();
        m.requests.with_label_values(&[route, &code]).inc();
        m.latency.with_label_values(&[route]).observe(elapsed);

        // APISIX's families: by route, service, consumer and node
        let service = ctx
            .route
            .and_then(|i| ctx.cfg.routes[i].service_id.as_deref())
            .unwrap_or("");
        let consumer = http_consumer_label(&ctx.plugin);
        let node = node_label(ctx);
        let who = [route, service, consumer, node.as_str()];
        fn with<'a>(first: &'a str, who: [&'a str; 4]) -> [&'a str; 5] {
            [first, who[0], who[1], who[2], who[3]]
        }
        m.http_status.with_label_values(&with(&code, who)).inc();
        let line = request_line_len(session.req_header());
        m.bandwidth
            .with_label_values(&with("ingress", who))
            .inc_by(request_length(session, line));
        m.bandwidth
            .with_label_values(&with("egress", who))
            .inc_by(bytes_sent(session));
        m.http_latency
            .with_label_values(&with("request", who))
            .observe(elapsed);
        let upstream = ctx.node.as_ref().and(
            ctx.upstream_done
                .or(ctx.upstream_header)
                .map(|d| d.as_secs_f64()),
        );
        if let Some(up) = upstream {
            m.http_latency
                .with_label_values(&with("upstream", who))
                .observe(up);
        }
        m.http_latency
            .with_label_values(&with("gateway", who))
            .observe((elapsed - upstream.unwrap_or(0.0)).max(0.0));
    }
}

/// The node label: the address the request went to (as APISIX's, the
/// node's IP), else the node's host; empty when none was picked.
fn node_label(ctx: &Ctx) -> String {
    let Some(node) = &ctx.node else {
        return String::new();
    };
    ctx.upstream_addr
        .as_deref()
        .and_then(|a| a.parse::<std::net::SocketAddr>().ok())
        .map(|a| a.ip().to_string())
        .unwrap_or_else(|| node.host.clone())
}

/// The status a request is logged and counted with: the response's, or as
/// nginx's `$status`, 499 when the client left before any response was sent.
fn logged_status(written: Option<u16>, e: Option<&pingora::Error>) -> u16 {
    match written {
        Some(status) => status,
        None if e.is_some_and(client_went_away) => 499,
        None => 0,
    }
}

/// Whether the error is the client's connection dying (it closed, or reading
/// from or writing to it failed): nothing to answer and nothing to fix.
fn client_went_away(e: &pingora::Error) -> bool {
    e.esource() == &pingora::ErrorSource::Downstream
        && matches!(
            e.etype(),
            ErrorType::WriteError | ErrorType::ReadError | ErrorType::ConnectionClosed
        )
}

#[cfg(test)]
mod tests {

    #[test]
    fn a_call_admitted_under_a_plan_has_no_consumer_label() {
        use crate::plugins::{Consumer, PluginCtx};
        use std::sync::Arc;
        let sub = "00000000-0000-4000-8000-0000000000c1";
        let mut planned = PluginCtx::default();
        crate::plans::call::admit(
            &mut planned,
            crate::plans::call::Selection {
                api: uuid::Uuid::nil(),
                plan: uuid::Uuid::nil(),
                plan_revision: 1,
                subscription: Some(sub.parse().unwrap()),
                application: None,
            },
        );
        assert_eq!(
            planned.consumer_name(),
            Some(sub),
            "the subscription scopes counters"
        );
        assert_eq!(super::http_consumer_label(&planned), "");

        let mut legacy = PluginCtx::default();
        legacy.identify_consumer(Arc::new(Consumer::new("alice")));
        assert_eq!(
            super::http_consumer_label(&legacy),
            crate::metrics::consumer_label(Some("alice"))
        );
    }

    fn vary_after(upstream: &[&str], names: &[&str]) -> Vec<String> {
        let mut h = super::ResponseHeader::build(200, None).unwrap();
        for v in upstream {
            h.append_header("vary", *v).unwrap();
        }
        let names: Vec<String> = names.iter().map(|n| n.to_string()).collect();
        super::merge_vary(&mut h, &names).unwrap();
        h.headers
            .get_all("vary")
            .iter()
            .map(|v| v.to_str().unwrap().to_string())
            .collect()
    }

    #[test]
    fn review149_normalizes_repeated_vary_names_only_when_merging() {
        let lines = ["Accept-Encoding, origin", "Origin, ACCEPT-ENCODING"];
        assert_eq!(vary_after(&lines, &[]), lines);
        assert_eq!(vary_after(&lines, &["Origin"]), ["Accept-Encoding, origin"]);
        assert_eq!(vary_after(&["Origin, ORIGIN"], &["Origin"]), ["Origin"]);
    }

    #[test]
    fn vary_names_merge_with_the_response_ones() {
        assert_eq!(vary_after(&[], &["Origin"]), ["Origin"]);
        assert_eq!(
            vary_after(&["Accept-Encoding"], &["Origin"]),
            ["Accept-Encoding, Origin"]
        );
        // several lines become one; names already there are not repeated
        assert_eq!(
            vary_after(&["Accept-Encoding", "origin"], &["Origin"]),
            ["Accept-Encoding, origin"]
        );
        assert_eq!(
            vary_after(&["Accept-Encoding, Origin"], &["Origin", "Origin"]),
            ["Accept-Encoding, Origin"]
        );
        // `*` already varies on everything
        assert_eq!(vary_after(&["*"], &["Origin"]), ["*"]);
        // nothing to add: the response is left as it is
        assert_eq!(vary_after(&["a", "b"], &[]), ["a", "b"]);
        assert!(vary_after(&[], &[]).is_empty());
    }

    #[test]
    fn the_logging_phase_runs_before_the_verdict() {
        use crate::waf::{Options, Request, RuleSet, Waf};
        let dir = tempfile::tempdir().unwrap();
        let rules = dir.path().join("rules.conf");
        std::fs::write(
            &rules,
            "SecAction \"id:81001,phase:5,pass,log,msg:'completion'\"\n",
        )
        .unwrap();
        let set = RuleSet::new(&Options {
            rules,
            error_log: None,
        })
        .unwrap();
        let profile = crate::config::WafProfile {
            id: "logging-phase".into(),
            ..Default::default()
        };
        let waf = Waf::load(&set, &profile).unwrap();
        let mut i = waf.begin(&Request {
            method: "GET",
            uri: "/",
            version: http::Version::HTTP_11,
            headers: &http::HeaderMap::new(),
            replaced: &[],
            client: None,
            server: None,
        });
        i.body(b"");
        i.response_headers(200, http::Version::HTTP_11, &http::HeaderMap::new());
        i.response_end();
        assert!(i.matched().is_empty());
        let detected = crate::metrics::metrics()
            .waf_requests
            .with_label_values(&["logging-phase", "detected"]);
        let before = detected.get();
        let outcome = super::waf_done(i, "orders");
        assert_eq!(outcome.verdict, "detected", "what the log store keeps");
        assert!(outcome.rules.unwrap().contains("81001"));
        assert_eq!(detected.get(), before + 1);
    }

    #[test]
    fn logged_status_is_499_when_the_client_left_before_any_response() {
        use super::logged_status;
        use pingora::{Error, ErrorType};
        let gone = Error::new(ErrorType::ConnectionClosed).into_down();
        let upstream_down = Error::new(ErrorType::ConnectionClosed).into_up();
        // nginx: the client closed before a response => 499 ...
        assert_eq!(logged_status(None, Some(&gone)), 499);
        // ... but once the response started, its status stands.
        assert_eq!(logged_status(Some(200), Some(&gone)), 200);
        assert_eq!(logged_status(Some(502), Some(&upstream_down)), 502);
        assert_eq!(logged_status(None, Some(&upstream_down)), 0);
        assert_eq!(logged_status(Some(204), None), 204);
        assert_eq!(logged_status(None, None), 0);
    }

    #[test]
    fn client_went_away_is_only_a_dead_downstream() {
        use super::client_went_away;
        use pingora::{Error, ErrorSource, ErrorType};
        let down = |t| Error::new(t).into_down();
        assert!(client_went_away(&down(ErrorType::WriteError)));
        assert!(client_went_away(&down(ErrorType::ReadError)));
        assert!(client_went_away(&down(ErrorType::ConnectionClosed)));
        // A malformed request is the client's fault but worth a line.
        assert!(!client_went_away(&down(ErrorType::InvalidHTTPHeader)));
        // The same failures upstream are the gateway's business.
        let up = Error::new(ErrorType::ConnectionClosed).into_up();
        assert_eq!(up.esource(), &ErrorSource::Upstream);
        assert!(!client_went_away(&up));
        assert!(!client_went_away(&Error::new(ErrorType::WriteError)));
    }
    use super::{with_query, without_query_args};

    #[test]
    fn replaces_the_query_string() {
        assert_eq!(with_query("/a?x=1&y=2", "q=1"), "/a?q=1");
        assert_eq!(with_query("/a", "q=1"), "/a?q=1");
        assert_eq!(with_query("/a?x=1", ""), "/a");
    }

    #[test]
    fn drops_named_query_args() {
        let drop = vec!["apikey".to_string()];
        assert_eq!(without_query_args("/a?apikey=k&x=1", &drop), "/a?x=1");
        assert_eq!(without_query_args("/a?apikey=k", &drop), "/a");
        assert_eq!(without_query_args("/a?apikeyx=1", &drop), "/a?apikeyx=1");
        assert_eq!(without_query_args("/a", &drop), "/a");
    }
}
