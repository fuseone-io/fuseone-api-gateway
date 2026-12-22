//! Stream proxy (layer 4): TCP connections proxied to an upstream, chosen
//! by stream routes (the APISIX `stream_routes` resource).
//!
//! Listeners are opened and closed as the configuration changes, without a
//! restart: the operator allows a set of ports (`--stream-ports
//! 9100-9199`), and the gateway listens on a port of that set while a stream
//! route names it in `server_port`. Ports given with `--stream-listen` are
//! always open, and also take the routes that name no port.
//!
//! A connection goes to the first route, in configuration order, whose
//! `server_port`, `server_addr` and `remote_addr` it meets (as APISIX's
//! `ip_port` router). The route's plugins (`ip-restriction`, `limit-conn`)
//! run once, when the connection is accepted; then the gateway connects to
//! a node of the upstream, trying further nodes when connecting fails, and
//! copies bytes both ways until either side closes or nothing moves for the
//! idle timeout. A connection no route takes, or that a plugin refuses, is
//! closed.

use crate::config::{Service, Snapshot, StreamRoute as RouteConf};
use crate::dns::DnsCache;
use crate::health::Outcome as Health;
use crate::ipmatch::IpMatcher;
use crate::lb::Balancer;
use crate::metrics::metrics;
use crate::plugins::{self, Outcome, PluginCtx, PluginRef, RequestInfo};
use crate::provider::Store;
use log::{debug, error, info, warn};
use serde_json::{Map, Value};
use std::collections::{BTreeSet, HashMap};
use std::net::{IpAddr, SocketAddr};
use std::ops::RangeInclusive;
use std::pin::Pin;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, OnceLock};
use std::task::{Context, Poll};
use std::time::{Duration, Instant};
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
use tokio::net::{TcpListener, TcpStream};

/// The plugins a stream route may use.
pub const PLUGINS: &[&str] = &["ip-restriction", "limit-conn"];

/// nginx's `proxy_connect_timeout` default.
const CONNECT_TIMEOUT: Duration = Duration::from_secs(60);
/// nginx's `proxy_timeout` default: the connection closes when no byte
/// moved, either way, for this long.
const IDLE_TIMEOUT: Duration = Duration::from_secs(600);

// ---- allowed ports ----------------------------------------------------------

/// The ports stream routes may open (`--stream-ports`).
#[derive(Debug, Clone, Default, PartialEq)]
pub struct Ports(Vec<RangeInclusive<u16>>);

impl Ports {
    /// Parses `9100-9199,5432`.
    pub fn parse(text: &str) -> Result<Self, String> {
        let mut ranges = Vec::new();
        for part in text.split(',').map(str::trim).filter(|p| !p.is_empty()) {
            let port = |s: &str| {
                s.trim()
                    .parse::<u16>()
                    .ok()
                    .filter(|p| *p > 0)
                    .ok_or_else(|| format!("invalid port {s:?}"))
            };
            let range = match part.split_once('-') {
                Some((a, b)) => port(a)?..=port(b)?,
                None => port(part)?..=port(part)?,
            };
            if range.is_empty() {
                return Err(format!("invalid port range {part}"));
            }
            ranges.push(range);
        }
        Ok(Ports(ranges))
    }

    pub fn contains(&self, port: u16) -> bool {
        self.0.iter().any(|r| r.contains(&port))
    }

    pub fn is_empty(&self) -> bool {
        self.0.is_empty()
    }
}

impl std::fmt::Display for Ports {
    /// As `--stream-ports` takes it.
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        let parts: Vec<String> = self
            .0
            .iter()
            .map(|r| match r.start() == r.end() {
                true => r.start().to_string(),
                false => format!("{}-{}", r.start(), r.end()),
            })
            .collect();
        f.write_str(&parts.join(","))
    }
}

static ALLOWED: OnceLock<Ports> = OnceLock::new();

/// Sets the ports stream routes may open; compiled configurations warn of
/// routes outside them. Call once, at startup.
pub fn set_ports(ports: Ports) {
    let _ = ALLOWED.set(ports);
}

/// The ports stream routes may open (see [`set_ports`]).
pub fn allowed() -> &'static Ports {
    static NONE: Ports = Ports(Vec::new());
    ALLOWED.get().unwrap_or(&NONE)
}

// ---- compiled routes --------------------------------------------------------

pub struct Route {
    pub id: String,
    pub service_id: Option<String>,
    pub server_port: Option<u16>,
    server_addr: Option<IpMatcher>,
    remote_addr: Option<IpMatcher>,
    /// By descending priority.
    pub plugins: Vec<PluginRef>,
    pub balancer: Option<Arc<Balancer>>,
    /// Set when the route cannot be served: the connections it takes are
    /// closed rather than left to a broader route.
    pub error: Option<String>,
}

impl Route {
    fn takes(&self, local: SocketAddr, peer: SocketAddr) -> bool {
        self.server_port.is_none_or(|p| p == local.port())
            && self
                .server_addr
                .as_ref()
                .is_none_or(|m| m.matches(&local.ip().to_string()))
            && self
                .remote_addr
                .as_ref()
                .is_none_or(|m| m.matches(&peer.ip().to_string()))
    }
}

/// The stream routes of a configuration revision.
#[derive(Default)]
pub struct Routes {
    pub routes: Vec<Route>,
}

impl Routes {
    /// The route that takes a connection arriving on `local` from `peer`.
    pub fn find(&self, local: SocketAddr, peer: SocketAddr) -> Option<&Route> {
        self.routes.iter().find(|r| r.takes(local, peer))
    }

    /// The ports routes name.
    pub fn ports(&self) -> BTreeSet<u16> {
        self.routes.iter().filter_map(|r| r.server_port).collect()
    }
}

fn matcher(what: &str, addr: &Option<String>, errors: &mut Vec<String>) -> Option<IpMatcher> {
    let a = addr.as_ref()?;
    IpMatcher::new(&[a])
        .map_err(|e| errors.push(format!("{what}: {e}")))
        .ok()
}

/// Compiles the stream routes of `s`. `ports` are the ports the gateway may
/// open (see [`set_ports`]); routes naming another port are kept, and warned
/// of: only a `--stream-listen` listener on that port takes them.
pub fn compile(
    s: &Snapshot,
    upstreams: &plugins::Upstreams,
    services: &HashMap<&str, &Service>,
    warnings: &mut Vec<String>,
) -> Routes {
    compile_with(s, upstreams, services, allowed(), warnings)
}

pub fn compile_with(
    s: &Snapshot,
    upstreams: &plugins::Upstreams,
    services: &HashMap<&str, &Service>,
    ports: &Ports,
    warnings: &mut Vec<String>,
) -> Routes {
    let mut routes = Vec::new();
    for r in &s.stream_routes {
        if r.sni.is_some() || !r.snis.is_empty() || r.tls_passthrough == Some(true) {
            // These take TLS connections by server name only; without
            // them a plain connection never matched in APISIX either.
            warnings.push(format!(
                "stream route {}: TLS routes (sni, tls_passthrough) are not supported yet",
                r.id
            ));
            continue;
        }
        if let Some(p) = r.server_port {
            if !ports.contains(p) {
                warnings.push(format!(
                    "stream route {}: server_port {p} is not in --stream-ports",
                    r.id
                ));
            }
        }
        routes.push(compile_route(r, upstreams, services));
    }
    for r in &routes {
        if let Some(e) = &r.error {
            warnings.push(format!("stream route {}: {e}", r.id));
        }
    }
    Routes { routes }
}

fn compile_route(
    r: &RouteConf,
    upstreams: &plugins::Upstreams,
    services: &HashMap<&str, &Service>,
) -> Route {
    let mut errors = Vec::new();
    if r.protocol.is_some() {
        errors.push("protocol (xRPC) is not supported".into());
    }
    let service = r.service_id.as_deref().and_then(|id| {
        let svc = services.get(id).copied();
        if svc.is_none() {
            errors.push(format!("service {id} not found"));
        }
        svc
    });

    // Plugins: service < route (APISIX's merge_service_stream_route).
    let mut merged: Map<String, Value> = service.map(|s| s.plugins.clone()).unwrap_or_default();
    for (k, v) in &r.plugins {
        merged.insert(k.clone(), v.clone());
    }
    for name in merged.keys() {
        if !PLUGINS.contains(&name.as_str()) {
            errors.push(format!("plugin {name} is not supported on stream routes"));
        }
    }
    let owner = |name: &str| {
        if r.plugins.contains_key(name) {
            format!("stream_route:{}", r.id)
        } else {
            format!("service:{}", r.service_id.as_deref().unwrap_or_default())
        }
    };
    let plugins = crate::engine::build_chain(
        &merged,
        owner,
        |name| !PLUGINS.contains(&name),
        upstreams,
        &mut errors,
    );

    // Upstream: route inline, route reference, service inline, service reference.
    fn by_id<'a, 'u>(
        upstreams: &plugins::Upstreams<'u>,
        id: &'a str,
    ) -> (&'a str, Option<&'u crate::config::Upstream>) {
        (id, upstreams.get(id).copied())
    }
    let (upstream, owner) = if let Some(up) = &r.upstream {
        (Some(up), format!("stream_routes/{}", r.id))
    } else if let Some((id, up)) = r.upstream_id.as_deref().map(|id| by_id(upstreams, id)) {
        if up.is_none() {
            errors.push(format!("upstream {id} not found"));
        }
        (up, format!("upstreams/{id}"))
    } else if let Some(svc) = service.filter(|s| s.upstream.is_some()) {
        (svc.upstream.as_ref(), format!("services/{}", svc.id))
    } else if let Some((id, up)) = service
        .and_then(|s| s.upstream_id.as_deref())
        .map(|id| by_id(upstreams, id))
    {
        if up.is_none() {
            errors.push(format!("upstream {id} not found"));
        }
        (up, format!("upstreams/{id}"))
    } else {
        errors.push("no upstream".into());
        (None, String::new())
    };
    let balancer = upstream.and_then(|up| match Balancer::stream(up, &owner) {
        Ok(b) => Some(Arc::new(b)),
        Err(e) => {
            errors.push(e);
            None
        }
    });

    let server_addr = matcher("server_addr", &r.server_addr, &mut errors);
    let remote_addr = matcher("remote_addr", &r.remote_addr, &mut errors);
    Route {
        id: r.id.clone(),
        service_id: r.service_id.clone(),
        server_port: r.server_port,
        server_addr,
        remote_addr,
        plugins,
        balancer,
        error: (!errors.is_empty()).then(|| errors.join("; ")),
    }
}

// ---- listeners --------------------------------------------------------------

/// The stream listeners: the fixed ones (`--stream-listen`), and those the
/// routes open within the allowed ports. Runs as a Pingora background
/// service.
pub struct Listeners {
    pub store: Store,
    pub dns: Arc<DnsCache>,
    /// Address the route ports are opened on (`--stream-bind`).
    pub bind: IpAddr,
    pub ports: Ports,
    /// `--stream-listen` listeners, bound at startup.
    pub fixed: std::sync::Mutex<Vec<std::net::TcpListener>>,
}

/// The ports to listen on for `routes`: those they name within `allowed`,
/// but for the ones a fixed listener has.
pub fn wanted(routes: &Routes, allowed: &Ports, fixed: &BTreeSet<u16>) -> BTreeSet<u16> {
    routes
        .ports()
        .into_iter()
        .filter(|p| allowed.contains(*p) && !fixed.contains(p))
        .collect()
}

#[async_trait::async_trait]
impl pingora::services::background::BackgroundService for Listeners {
    async fn start(&self, mut shutdown: pingora::server::ShutdownWatch) {
        let shared = Arc::new(Shared {
            store: self.store.clone(),
            dns: self.dns.clone(),
        });
        let fixed: Vec<std::net::TcpListener> =
            std::mem::take(&mut *self.fixed.lock().unwrap_or_else(|p| p.into_inner()));
        let mut fixed_ports = BTreeSet::new();
        let mut tasks = Vec::new();
        for l in fixed {
            let addr = l.local_addr().ok();
            match l
                .set_nonblocking(true)
                .and_then(|_| TcpListener::from_std(l))
            {
                Ok(l) => {
                    if let Some(a) = addr {
                        fixed_ports.insert(a.port());
                        info!("stream: listening on {a}");
                    }
                    tasks.push(tokio::spawn(accept(l, shared.clone())));
                }
                Err(e) => error!("stream: listener {addr:?}: {e}"),
            }
        }

        let mut open: HashMap<u16, tokio::task::JoinHandle<()>> = HashMap::new();
        // Ports that could not be opened, and when that was last tried.
        let mut failed: HashMap<u16, Instant> = HashMap::new();
        let mut revision = None;
        loop {
            let cfg = self.store.load();
            let retry = failed
                .values()
                .any(|at| at.elapsed() >= Duration::from_secs(5));
            if revision != Some(cfg.revision) || retry {
                revision = Some(cfg.revision);
                let want = wanted(&cfg.stream, &self.ports, &fixed_ports);
                open.retain(|port, task| {
                    let keep = want.contains(port);
                    if !keep {
                        task.abort();
                        info!("stream: closed port {port}, no route uses it");
                    }
                    keep
                });
                failed.retain(|p, _| want.contains(p));
                let closed: Vec<u16> = want
                    .iter()
                    .copied()
                    .filter(|p| !open.contains_key(p))
                    .collect();
                for port in closed {
                    if failed
                        .get(&port)
                        .is_some_and(|at| at.elapsed() < Duration::from_secs(5))
                    {
                        continue;
                    }
                    let addr = SocketAddr::new(self.bind, port);
                    match TcpListener::bind(addr).await {
                        Ok(l) => {
                            info!("stream: listening on {addr}");
                            failed.remove(&port);
                            open.insert(port, tokio::spawn(accept(l, shared.clone())));
                        }
                        Err(e) => {
                            if !failed.contains_key(&port) {
                                error!("stream: cannot listen on {addr}: {e}");
                            }
                            failed.insert(port, Instant::now());
                        }
                    }
                }
                metrics().stream_ports.set(open.len() as i64);
            }
            tokio::select! {
                _ = tokio::time::sleep(Duration::from_millis(200)) => {}
                _ = shutdown.changed() => break,
            }
        }
        for t in open.into_values().chain(tasks) {
            t.abort();
        }
    }
}

struct Shared {
    store: Store,
    dns: Arc<DnsCache>,
}

async fn accept(listener: TcpListener, shared: Arc<Shared>) {
    loop {
        match listener.accept().await {
            Ok((client, peer)) => {
                let shared = shared.clone();
                tokio::spawn(async move {
                    let Ok(local) = client.local_addr() else {
                        return;
                    };
                    let _ = client.set_nodelay(true);
                    serve(client, local, peer, &shared).await;
                });
            }
            Err(e) => {
                // Out of descriptors and the like: back off a little.
                warn!("stream: accept: {e}");
                tokio::time::sleep(Duration::from_millis(100)).await;
            }
        }
    }
}

// ---- proxying ---------------------------------------------------------------

trait Io: AsyncRead + AsyncWrite + Unpin + Send {}
impl<T: AsyncRead + AsyncWrite + Unpin + Send> Io for T {}

/// Counts a finished connection.
fn count(route: &str, result: &str) {
    metrics()
        .stream_connections
        .with_label_values(&[route, result])
        .inc();
}

async fn serve(client: TcpStream, local: SocketAddr, peer: SocketAddr, shared: &Shared) {
    // Only what the connection needs outlives this: a long connection must
    // not keep the whole configuration revision it started with.
    let Some((route_id, balancer, ctx)) = admit(&shared.store.load_full(), local, peer) else {
        return;
    };
    if !ctx.delay.is_zero() {
        tokio::time::sleep(ctx.delay).await;
    }
    let Some(upstream) = connect(&balancer, &shared.dns).await else {
        warn!("stream route {route_id}: no upstream node reachable");
        count(&route_id, "upstream_error");
        return;
    };
    let idle = match (balancer.timeouts.send, balancer.timeouts.read) {
        (None, None) => IDLE_TIMEOUT,
        (a, b) => a.max(b).unwrap_or(IDLE_TIMEOUT),
    };
    metrics().stream_active.inc();
    let result = relay(client, upstream, idle).await;
    metrics().stream_active.dec();
    count(&route_id, if result { "proxied" } else { "idle_timeout" });
    // limit-conn's counts are released here, with ctx.
    drop(ctx);
}

/// Finds the connection's route and runs its plugins: the route's id and
/// upstream, and the plugins' context (delay, held counts); `None` when
/// the connection is to be closed.
fn admit(
    cfg: &crate::engine::Compiled,
    local: SocketAddr,
    peer: SocketAddr,
) -> Option<(String, Arc<Balancer>, PluginCtx)> {
    let Some(route) = cfg.stream.find(local, peer) else {
        debug!("stream: no route for {peer} on {local}");
        count("", "no_route");
        return None;
    };
    let balancer = match (&route.error, &route.balancer) {
        (None, Some(b)) => b.clone(),
        (e, _) => {
            debug!("stream route {}: closing {peer}: {e:?}", route.id);
            count(&route.id, "error");
            return None;
        }
    };
    // The plugins run once per connection.
    let headers = http::HeaderMap::new();
    let ip = peer.ip().to_string();
    let req = RequestInfo {
        method: "",
        path: "",
        query: None,
        host: "",
        headers: &headers,
        client_ip: &ip,
        https: false,
        http10: false,
        route_id: &route.id,
        service_id: route.service_id.as_deref(),
    };
    let mut ctx = PluginCtx {
        server_addr: Some(local),
        remote_port: Some(peer.port()),
        plugin_metadata: cfg.plugin_metadata.clone(),
        ..Default::default()
    };
    for p in &route.plugins {
        if let Outcome::Reply(r) = p.access(&req, &mut ctx, &cfg.consumers) {
            debug!(
                "stream route {}: {} refused {peer} ({})",
                route.id,
                p.name(),
                r.status
            );
            count(&route.id, "refused");
            return None;
        }
    }
    ctx.plugin_metadata = Default::default();
    Some((route.id.clone(), balancer, ctx))
}

/// Connects to a node of the upstream, trying others when that fails.
async fn connect(b: &Balancer, dns: &DnsCache) -> Option<Box<dyn Io>> {
    let started = Instant::now();
    let mut tried = Vec::new();
    while let Some(node) = b.pick(&tried) {
        tried.push(node.clone());
        let timeout = b.timeouts.connect.unwrap_or(CONNECT_TIMEOUT);
        let attempt = async {
            let addr = dns.resolve(&node.host, node.port).await?;
            let tcp = TcpStream::connect(addr).await?;
            let _ = tcp.set_nodelay(true);
            if !b.tls {
                return Ok(Box::new(tcp) as Box<dyn Io>);
            }
            let sni = match &b.pass_host {
                crate::lb::PassHost::Rewrite(h) => h.as_str(),
                _ => node.host.as_str(),
            };
            crate::health::tls(tcp, sni, b.verify)
                .await
                .map(|s| Box::new(s) as Box<dyn Io>)
                .map_err(std::io::Error::other)
        };
        let outcome = match tokio::time::timeout(timeout, attempt).await {
            Ok(Ok(s)) => {
                if b.passive() {
                    b.report(&node, Health::Success);
                }
                return Some(s);
            }
            Ok(Err(e)) => {
                debug!("stream: connecting to {}:{}: {e}", node.host, node.port);
                Health::TcpFailure
            }
            Err(_) => {
                debug!(
                    "stream: connecting to {}:{} timed out",
                    node.host, node.port
                );
                Health::Timeout
            }
        };
        if b.passive() {
            b.report(&node, outcome);
        }
        let out_of_time = b.retry_timeout.is_some_and(|t| started.elapsed() >= t);
        if tried.len() > b.retries || out_of_time {
            break;
        }
    }
    None
}

/// Copies both ways until both sides are done; `false` when the
/// connection was closed for being idle.
async fn relay(client: TcpStream, upstream: Box<dyn Io>, idle: Duration) -> bool {
    let start = Instant::now();
    let last = Arc::new(AtomicU64::new(0));
    let mut client = Tracked {
        inner: client,
        start,
        last: last.clone(),
    };
    let mut upstream = Tracked {
        inner: upstream,
        start,
        last: last.clone(),
    };
    let watch = async {
        loop {
            let since = start
                .elapsed()
                .saturating_sub(Duration::from_millis(last.load(Ordering::Relaxed)));
            if since >= idle {
                return;
            }
            tokio::time::sleep(idle - since).await;
        }
    };
    tokio::select! {
        r = tokio::io::copy_bidirectional(&mut client, &mut upstream) => {
            if let Err(e) = r {
                debug!("stream: relay ended: {e}");
            }
            true
        }
        _ = watch => false,
    }
}

/// A stream that notes when bytes last moved through it.
struct Tracked<S> {
    inner: S,
    start: Instant,
    last: Arc<AtomicU64>,
}

impl<S> Tracked<S> {
    fn touch(&self) {
        self.last
            .store(self.start.elapsed().as_millis() as u64, Ordering::Relaxed);
    }
}

impl<S: AsyncRead + Unpin> AsyncRead for Tracked<S> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<std::io::Result<()>> {
        let before = buf.filled().len();
        let r = Pin::new(&mut self.inner).poll_read(cx, buf);
        if matches!(r, Poll::Ready(Ok(()))) && buf.filled().len() > before {
            self.touch();
        }
        r
    }
}

impl<S: AsyncWrite + Unpin> AsyncWrite for Tracked<S> {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        data: &[u8],
    ) -> Poll<std::io::Result<usize>> {
        let r = Pin::new(&mut self.inner).poll_write(cx, data);
        if matches!(r, Poll::Ready(Ok(n)) if n > 0) {
            self.touch();
        }
        r
    }
    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.inner).poll_flush(cx)
    }
    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.inner).poll_shutdown(cx)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn routes(v: Value, ports: &str) -> (Routes, Vec<String>) {
        let s = Snapshot::from_json(&v.to_string()).unwrap();
        let upstreams: plugins::Upstreams = s
            .upstreams
            .iter()
            .filter_map(|u| u.id.as_deref().map(|id| (id, u)))
            .collect();
        let services = s.services.iter().map(|x| (x.id.as_str(), x)).collect();
        let mut warnings = Vec::new();
        let r = compile_with(
            &s,
            &upstreams,
            &services,
            &Ports::parse(ports).unwrap(),
            &mut warnings,
        );
        (r, warnings)
    }

    fn addr(s: &str) -> SocketAddr {
        s.parse().unwrap()
    }

    #[test]
    fn parses_allowed_ports() {
        let p = Ports::parse("9100-9102, 5432").unwrap();
        assert!(p.contains(9100) && p.contains(9102) && p.contains(5432));
        assert!(!p.contains(9103) && !p.contains(80));
        assert!(Ports::parse("").unwrap().is_empty());
        assert!(Ports::parse("9200-9100").is_err());
        assert!(Ports::parse("0").is_err());
        assert!(Ports::parse("70000").is_err());
        assert!(Ports::parse("a-b").is_err());
        assert_eq!(p.to_string(), "9100-9102,5432", "as the option takes it");
    }

    #[test]
    fn routes_match_port_addresses_in_order() {
        let up = json!({"nodes": {"127.0.0.1:1": 1}});
        let (r, warnings) = routes(
            json!({"stream_routes": [
                {"id": "office", "server_port": 9100, "remote_addr": "10.0.0.0/8", "upstream": up},
                {"id": "lan", "server_port": 9100, "server_addr": "192.168.1.1", "upstream": up},
                {"id": "any9100", "server_port": 9100, "upstream": up},
                {"id": "anyport", "upstream": up}
            ]}),
            "9100-9199",
        );
        assert!(warnings.is_empty(), "{warnings:?}");
        let find = |local: &str, peer: &str| r.find(addr(local), addr(peer)).map(|r| r.id.as_str());
        assert_eq!(find("192.168.1.1:9100", "10.1.1.1:5000"), Some("office"));
        assert_eq!(find("192.168.1.1:9100", "172.16.0.1:5000"), Some("lan"));
        assert_eq!(find("192.168.1.2:9100", "172.16.0.1:5000"), Some("any9100"));
        assert_eq!(find("192.168.1.2:9200", "172.16.0.1:5000"), Some("anyport"));
        assert_eq!(r.ports(), BTreeSet::from([9100]));
    }

    #[test]
    fn upstreams_and_plugins_come_from_the_service() {
        let (r, warnings) = routes(
            json!({
                "upstreams": [{"id": "u1", "nodes": {"10.0.0.1:5432": 1}, "scheme": "tls"}],
                "services": [{"id": "s1", "upstream_id": "u1",
                    "plugins": {"ip-restriction": {"whitelist": ["10.0.0.0/8"]}}}],
                "stream_routes": [
                    {"id": "a", "server_port": 9100, "service_id": "s1"},
                    {"id": "b", "server_port": 9101, "service_id": "s1",
                     "plugins": {"limit-conn": {"conn": 1, "burst": 0,
                        "default_conn_delay": 0.1, "key": "remote_addr"}}}
                ]
            }),
            "9100-9199",
        );
        assert!(warnings.is_empty(), "{warnings:?}");
        let a = &r.routes[0];
        assert!(a.error.is_none());
        assert!(a.balancer.as_ref().unwrap().tls);
        assert_eq!(a.plugins.len(), 1);
        let names: Vec<_> = r.routes[1].plugins.iter().map(|p| p.name()).collect();
        assert_eq!(names, vec!["ip-restriction", "limit-conn"], "by priority");
    }

    #[test]
    fn routes_that_cannot_be_served_close_their_connections() {
        let up = json!({"nodes": {"127.0.0.1:1": 1}});
        let (r, warnings) = routes(
            json!({"stream_routes": [
                {"id": "redis", "server_port": 9100, "protocol": {"name": "redis"}, "upstream": up},
                {"id": "plugin", "server_port": 9101, "plugins": {"key-auth": {}}, "upstream": up},
                {"id": "none", "server_port": 9102},
                {"id": "missing", "server_port": 9103, "upstream_id": "nope"},
                {"id": "udp", "server_port": 9104,
                 "upstream": {"scheme": "udp", "nodes": {"127.0.0.1:1": 1}}},
                {"id": "bad", "server_port": 9105, "remote_addr": "not-an-ip", "upstream": up}
            ]}),
            "9100-9199",
        );
        let errors: Vec<_> = r.routes.iter().map(|r| r.error.clone().unwrap()).collect();
        assert!(errors[0].contains("xRPC"), "{}", errors[0]);
        assert!(errors[1].contains("key-auth"), "{}", errors[1]);
        assert!(errors[2].contains("no upstream"), "{}", errors[2]);
        assert!(
            errors[3].contains("upstream nope not found"),
            "{}",
            errors[3]
        );
        assert!(errors[4].contains("udp"), "{}", errors[4]);
        assert!(errors[5].contains("remote_addr"), "{}", errors[5]);
        assert_eq!(warnings.len(), 6);
        // the route stays: its port's connections do not fall to another route
        assert_eq!(
            r.find(addr("127.0.0.1:9100"), addr("127.0.0.1:1"))
                .unwrap()
                .id,
            "redis"
        );
    }

    #[test]
    fn tls_routes_wait_and_foreign_ports_are_warned_of() {
        let up = json!({"nodes": {"127.0.0.1:1": 1}});
        let (r, warnings) = routes(
            json!({"stream_routes": [
                {"id": "sni", "server_port": 9100, "sni": "db.example", "upstream": up},
                {"id": "far", "server_port": 5432, "upstream": up}
            ]}),
            "9100-9199",
        );
        assert_eq!(r.routes.len(), 1, "sni routes are left out");
        assert_eq!(warnings.len(), 2);
        assert!(warnings[0].contains("TLS routes"));
        assert!(warnings[1].contains("server_port 5432 is not in --stream-ports"));
        // a port outside the allowed ones is not opened, nor one a fixed
        // listener has
        let (r, _) = routes(
            json!({"stream_routes": [
                {"id": "a", "server_port": 9100, "upstream": up},
                {"id": "b", "server_port": 9101, "upstream": up},
                {"id": "c", "server_port": 5432, "upstream": up}
            ]}),
            "9100-9199",
        );
        let allowed = Ports::parse("9100-9199").unwrap();
        assert_eq!(
            wanted(&r, &allowed, &BTreeSet::from([9101])),
            BTreeSet::from([9100])
        );
    }

    #[tokio::test]
    async fn relay_closes_idle_connections() {
        let (client, mut far_client) = pair().await;
        let (upstream, _far_upstream) = pair().await;
        let started = Instant::now();
        let relayed = tokio::spawn(relay(
            client,
            Box::new(upstream),
            Duration::from_millis(200),
        ));
        // bytes moving keep it open
        use tokio::io::AsyncWriteExt;
        for _ in 0..3 {
            tokio::time::sleep(Duration::from_millis(120)).await;
            far_client.write_all(b"x").await.unwrap();
        }
        assert!(!relayed.is_finished());
        assert!(!relayed.await.unwrap(), "closed for being idle");
        assert!(started.elapsed() >= Duration::from_millis(500));
    }

    async fn pair() -> (TcpStream, TcpStream) {
        let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let a = TcpStream::connect(l.local_addr().unwrap()).await.unwrap();
        let (b, _) = l.accept().await.unwrap();
        (b, a)
    }
}
