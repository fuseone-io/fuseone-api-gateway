// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Stream proxy (layer 4): TCP connections proxied to an upstream, chosen
//! by stream routes (the APISIX `stream_routes` resource).
//!
//! Listeners are opened and closed as the configuration changes, without a
//! restart: the operator allows a set of ports (`--stream-ports
//! 9100-9199`), and the gateway listens on a port of that set while a stream
//! route names it in `server_port`. Ports given with `--stream-listen` are
//! always open, and also take the routes that name no port.
//!
//! A connection goes to the first route, in configuration order (id order
//! from the Admin API or the control plane), whose `server_port`,
//! `server_addr` and `remote_addr` it meets (as APISIX's `ip_port` router,
//! which goes by its load order: ids at start, later routes at the end). The route's plugins (`ip-restriction`, `limit-conn`,
//! `mqtt-proxy`, `traffic-split`) run once, when the connection is
//! accepted; then the gateway connects to a node of the upstream (or of the
//! one traffic-split chose), trying further nodes when connecting fails,
//! and copies bytes both ways until either side closes or nothing moves for
//! the idle timeout. A connection no route takes, or that a plugin refuses,
//! is closed. `syslog` logs each connection when it ends.
//!
//! TLS, by port, as APISIX's `stream_proxy` listeners: on
//! `--stream-tls-ports` the gateway terminates TLS with the certificate of
//! the server name asked for, and routes by that name (`sni`, `snis`); on
//! `--stream-passthrough-ports` it reads the server name from the
//! ClientHello and passes the encrypted bytes on; on a port in both, a route
//! with `tls_passthrough` gets the encrypted bytes and the others the
//! decrypted ones. Routes with a server name are tried first: exact names,
//! then `*.` wildcards, longest first; then the routes without one.
//!
//! UDP (see [`udp`]): ports of `--stream-udp-ports` are opened for UDP as
//! the TCP ones, and `--stream-udp-listen` are always open; a client's
//! datagrams make a session with a node of the route's upstream.

mod hello;
mod mqtt;
mod udp;

use crate::config::{Service, Snapshot, StreamRoute as RouteConf};
use crate::dns::DnsCache;
use crate::health::Outcome as Health;
use crate::ipmatch::IpMatcher;
use crate::lb::Balancer;
use crate::metrics::metrics;
use crate::plugins::{self, Outcome, PluginCtx, PluginRef, RequestInfo};
use crate::provider::Store;
use log::{debug, error, info, warn};
use openssl::ssl::SslAcceptor;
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
use tokio::net::{TcpListener, TcpStream, UdpSocket};

/// The plugins a stream route may use.
pub const PLUGINS: &[&str] = &[
    "ip-restriction",
    "limit-conn",
    "mqtt-proxy",
    "traffic-split",
    "syslog",
];

/// The `status` a refused connection or session is logged with.
const REFUSED: u16 = 1;

/// The plugins with a log phase, run when a connection or session ends.
const LOGGERS: &[&str] = &["syslog"];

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

/// The stream ports and what the gateway does with TLS on them.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct Modes {
    /// Ports stream routes may open (`--stream-ports`).
    pub ports: Ports,
    /// Ports that terminate TLS (`--stream-tls-ports`).
    pub tls: Ports,
    /// Ports that route TLS by the ClientHello's server name without
    /// terminating it (`--stream-passthrough-ports`).
    pub passthrough: Ports,
    /// Ports stream routes may open for UDP (`--stream-udp-ports`).
    pub udp: Ports,
}

/// What a stream port does with TLS.
#[derive(Debug, Clone, Copy, PartialEq)]
pub enum Mode {
    Plain,
    Tls,
    Passthrough,
    /// Terminated or passed through, as the route says.
    Mixed,
}

impl Modes {
    pub fn mode(&self, port: u16) -> Mode {
        match (self.tls.contains(port), self.passthrough.contains(port)) {
            (false, false) => Mode::Plain,
            (true, false) => Mode::Tls,
            (false, true) => Mode::Passthrough,
            (true, true) => Mode::Mixed,
        }
    }
}

static MODES: OnceLock<Modes> = OnceLock::new();

/// Sets the stream ports and their TLS modes; compiled configurations warn
/// of routes that cannot match on them. Call once, at startup.
pub fn set_modes(modes: Modes) {
    let _ = MODES.set(modes);
}

pub(crate) fn modes() -> &'static Modes {
    static NONE: OnceLock<Modes> = OnceLock::new();
    MODES
        .get()
        .unwrap_or_else(|| NONE.get_or_init(Modes::default))
}

/// The ports stream routes may open, TCP or UDP (see [`set_modes`]).
pub fn allowed() -> Ports {
    let m = modes();
    let mut all = m.ports.0.clone();
    for r in &m.udp.0 {
        if !all.contains(r) {
            all.push(r.clone());
        }
    }
    Ports(all)
}

// ---- compiled routes --------------------------------------------------------

pub struct Route {
    pub id: String,
    pub service_id: Option<String>,
    pub server_port: Option<u16>,
    server_addr: Option<IpMatcher>,
    remote_addr: Option<IpMatcher>,
    /// The server names it takes (lowercase); empty: any connection.
    pub snis: Vec<String>,
    /// On a port that both terminates and passes TLS through, the
    /// connection's bytes go on still encrypted.
    pub passthrough: bool,
    /// By descending priority.
    pub plugins: Vec<PluginRef>,
    /// `mqtt-proxy`: the CONNECT packet is read and checked (priority 1000).
    mqtt: Option<mqtt::Conf>,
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
    /// Routes by exact server name, in configuration order.
    exact: HashMap<String, Vec<usize>>,
    /// Routes by wildcard (`*.example.com` kept as `.example.com`, `*` as
    /// ``), the longest first.
    wildcard: Vec<(String, Vec<usize>)>,
    /// Routes without a server name.
    other: Vec<usize>,
}

impl Routes {
    fn new(routes: Vec<Route>) -> Self {
        let mut exact: HashMap<String, Vec<usize>> = HashMap::new();
        let mut wildcard: Vec<(String, Vec<usize>)> = Vec::new();
        let mut other = Vec::new();
        for (i, r) in routes.iter().enumerate() {
            if r.snis.is_empty() {
                other.push(i);
            }
            for sni in &r.snis {
                match sni.strip_prefix('*') {
                    Some(suffix) => match wildcard.iter_mut().find(|(s, _)| s == suffix) {
                        Some((_, v)) => v.push(i),
                        None => wildcard.push((suffix.to_string(), vec![i])),
                    },
                    None => exact.entry(sni.clone()).or_default().push(i),
                }
            }
        }
        wildcard.sort_by_key(|(s, _)| std::cmp::Reverse(s.len()));
        Routes {
            routes,
            exact,
            wildcard,
            other,
        }
    }

    /// The route that takes a connection arriving on `local` from `peer`,
    /// asking for server name `sni` (TLS).
    pub fn find(&self, local: SocketAddr, peer: SocketAddr, sni: Option<&str>) -> Option<&Route> {
        let named = sni.into_iter().flat_map(|sni| {
            let wild = self
                .wildcard
                .iter()
                .filter(move |(suffix, _)| sni.ends_with(suffix.as_str()))
                .map(|(_, v)| v);
            self.exact.get(sni).into_iter().chain(wild)
        });
        named
            .chain(std::iter::once(&self.other))
            .flatten()
            .map(|&i| &self.routes[i])
            .find(|r| r.takes(local, peer))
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

/// Compiles the stream routes of `s` for the ports set with [`set_modes`];
/// routes that cannot match on them are kept, and warned of: a
/// `--stream-listen` listener may still take them.
pub fn compile(
    s: &Snapshot,
    upstreams: &plugins::Upstreams,
    services: &HashMap<&str, &Service>,
    warnings: &mut Vec<String>,
) -> Routes {
    compile_with(s, upstreams, services, modes(), warnings)
}

pub fn compile_with(
    s: &Snapshot,
    upstreams: &plugins::Upstreams,
    services: &HashMap<&str, &Service>,
    modes: &Modes,
    warnings: &mut Vec<String>,
) -> Routes {
    let lists = crate::lists::Catalog::new(s, warnings);
    compile_with_lists(s, upstreams, services, modes, &lists, warnings)
}

pub(crate) fn compile_with_lists(
    s: &Snapshot,
    upstreams: &plugins::Upstreams,
    services: &HashMap<&str, &Service>,
    modes: &Modes,
    lists: &crate::lists::Catalog,
    warnings: &mut Vec<String>,
) -> Routes {
    let mut routes = Vec::new();
    for r in &s.stream_routes {
        let named = r.sni.is_some() || !r.snis.is_empty();
        if let Some(p) = r.server_port {
            let mode = modes.mode(p);
            if !modes.ports.contains(p) && !modes.udp.contains(p) {
                warnings.push(format!(
                    "stream route {}: server_port {p} is not in --stream-ports or \
                     --stream-udp-ports",
                    r.id
                ));
            } else if named && mode == Mode::Plain {
                warnings.push(format!(
                    "stream route {}: sni matches TLS connections only, and port {p} is \
                     not in --stream-tls-ports or --stream-passthrough-ports",
                    r.id
                ));
            }
            if r.tls_passthrough == Some(true) && mode == Mode::Tls {
                warnings.push(format!(
                    "stream route {}: tls_passthrough needs port {p} in \
                     --stream-passthrough-ports too; its connections are terminated",
                    r.id
                ));
            }
        }
        let route = compile_route(r, upstreams, services, lists);
        if let (Some(p), Some(b)) = (r.server_port, &route.balancer) {
            if b.tls && modes.udp.contains(p) {
                warnings.push(format!(
                    "stream route {}: its upstream speaks TLS, which UDP port {p} cannot \
                     carry; its datagrams are dropped",
                    r.id
                ));
            }
        }
        routes.push(route);
    }
    for r in &routes {
        if let Some(e) = &r.error {
            warnings.push(format!("stream route {}: {e}", r.id));
        }
    }
    Routes::new(routes)
}

fn compile_route(
    r: &RouteConf,
    upstreams: &plugins::Upstreams,
    services: &HashMap<&str, &Service>,
    lists: &crate::lists::Catalog,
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
    lists.apply(&mut merged);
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
    let plugins = crate::engine::build_chain_with(
        &merged,
        owner,
        |name| !PLUGINS.contains(&name) || name == "mqtt-proxy",
        |name, conf, owner| build_plugin(name, conf, owner, upstreams),
        &mut errors,
    );
    let mqtt = merged
        .get("mqtt-proxy")
        .and_then(|c| mqtt::Conf::from_conf(c).map_err(|e| errors.push(e)).ok());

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
        snis: r
            .sni
            .iter()
            .chain(&r.snis)
            .map(|s| crate::tls::normalize_sni(s))
            .collect(),
        passthrough: r.tls_passthrough == Some(true),
        plugins,
        mqtt,
        balancer,
        error: (!errors.is_empty()).then(|| errors.join("; ")),
    }
}

/// Builds a stream route's plugin: traffic-split's upstreams are stream
/// upstreams, and syslog logs only with a `log_format`.
fn build_plugin(
    name: &str,
    conf: &Value,
    owner: &str,
    upstreams: &plugins::Upstreams,
) -> Result<Option<Box<dyn plugins::Plugin>>, plugins::BuildError> {
    use crate::plugins::observability::syslog::Syslog;
    use crate::plugins::traffic::traffic_split::TrafficSplit;
    match name {
        "traffic-split" => Ok(Some(Box::new(TrafficSplit::for_stream(conf, upstreams)?))),
        "syslog" => Ok(
            Syslog::for_stream(conf, &plugins::state_key(owner, name, conf))?
                .map(|p| Box::new(p) as Box<dyn plugins::Plugin>),
        ),
        _ => plugins::build(name, conf, owner, upstreams),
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
    /// Ports opened for UDP (`--stream-udp-ports`).
    pub udp_ports: Ports,
    /// `--stream-listen` listeners, bound at startup.
    pub fixed: std::sync::Mutex<Vec<std::net::TcpListener>>,
    /// `--stream-udp-listen` sockets, bound at startup.
    pub fixed_udp: std::sync::Mutex<Vec<std::net::UdpSocket>>,
    /// Terminates TLS on `--stream-tls-ports` (see [`acceptor`]).
    pub acceptor: Option<Arc<SslAcceptor>>,
    /// The server name of TLS connections that ask for none, for their
    /// certificate and their route (APISIX's `fallback_sni`).
    pub fallback_sni: Option<String>,
}

/// The TLS server of the stream ports: the certificate is chosen by the
/// server name asked for, from the configuration being served (`fallback`
/// for clients that ask for none), as on the HTTPS listener.
pub fn acceptor(
    store: Store,
    groups: &str,
    fallback: Option<String>,
) -> Result<SslAcceptor, String> {
    use crate::tls::normalize_sni;
    use openssl::ssl::{NameType, SniError, SslMethod};
    let mut b =
        SslAcceptor::mozilla_intermediate_v5(SslMethod::tls()).map_err(|e| e.to_string())?;
    b.set_groups_list(groups).map_err(|e| e.to_string())?;
    b.set_servername_callback(move |ssl, _| {
        let sni = ssl
            .servername(NameType::HOST_NAME)
            .map(normalize_sni)
            .or_else(|| fallback.clone());
        let miss = |reason: &str| {
            metrics().tls_sni_misses.with_label_values(&[reason]).inc();
            Err(SniError::ALERT_FATAL)
        };
        let Some(sni) = sni else {
            return miss("no_sni");
        };
        let cfg = store.load();
        let Some(cert) = cfg.tls.lookup(&sni) else {
            return miss("unknown_sni");
        };
        crate::tls::use_cert(ssl, cert, true).map_err(|e| {
            error!("stream: TLS certificate for {sni}: {e}");
            SniError::ALERT_FATAL
        })
    });
    Ok(b.build())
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
            acceptor: self.acceptor.clone(),
            fallback_sni: self.fallback_sni.clone(),
        });
        let fixed: Vec<std::net::TcpListener> =
            std::mem::take(&mut *self.fixed.lock().unwrap_or_else(|p| p.into_inner()));
        let fixed_udp: Vec<std::net::UdpSocket> =
            std::mem::take(&mut *self.fixed_udp.lock().unwrap_or_else(|p| p.into_inner()));
        let mut fixed_ports = BTreeSet::new();
        let mut fixed_udp_ports = BTreeSet::new();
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
        for s in fixed_udp {
            let addr = s.local_addr().ok();
            let opened = s
                .set_nonblocking(true)
                .and_then(|_| UdpSocket::from_std(s))
                .and_then(|s| udp::want_destination(&s).map(|_| s));
            match opened {
                Ok(s) => {
                    if let Some(a) = addr {
                        fixed_udp_ports.insert(a.port());
                        info!("stream: listening on {a} (udp)");
                    }
                    tasks.push(tokio::spawn(udp::serve(s, shared.clone())));
                }
                Err(e) => error!("stream: udp listener {addr:?}: {e}"),
            }
        }

        let mut open: HashMap<(Proto, u16), tokio::task::JoinHandle<()>> = HashMap::new();
        // Ports that could not be opened, and when that was last tried.
        let mut failed: HashMap<(Proto, u16), Instant> = HashMap::new();
        let mut revision = None;
        loop {
            let cfg = self.store.load();
            let retry = failed
                .values()
                .any(|at| at.elapsed() >= Duration::from_secs(5));
            if revision != Some(cfg.revision) || retry {
                revision = Some(cfg.revision);
                let want: BTreeSet<(Proto, u16)> = wanted(&cfg.stream, &self.ports, &fixed_ports)
                    .into_iter()
                    .map(|p| (Proto::Tcp, p))
                    .chain(
                        wanted(&cfg.stream, &self.udp_ports, &fixed_udp_ports)
                            .into_iter()
                            .map(|p| (Proto::Udp, p)),
                    )
                    .collect();
                open.retain(|key, task| {
                    let keep = want.contains(key);
                    if !keep {
                        task.abort();
                        info!("stream: closed port {}{}, no route uses it", key.1, key.0);
                    }
                    keep
                });
                failed.retain(|k, _| want.contains(k));
                let closed: Vec<(Proto, u16)> = want
                    .iter()
                    .copied()
                    .filter(|k| !open.contains_key(k))
                    .collect();
                for key in closed {
                    if failed
                        .get(&key)
                        .is_some_and(|at| at.elapsed() < Duration::from_secs(5))
                    {
                        continue;
                    }
                    let addr = SocketAddr::new(self.bind, key.1);
                    let task = match key.0 {
                        Proto::Tcp => TcpListener::bind(addr)
                            .await
                            .map(|l| tokio::spawn(accept(l, shared.clone()))),
                        Proto::Udp => match UdpSocket::bind(addr).await {
                            Ok(s) => udp::want_destination(&s)
                                .map(|_| tokio::spawn(udp::serve(s, shared.clone()))),
                            Err(e) => Err(e),
                        },
                    };
                    match task {
                        Ok(task) => {
                            info!("stream: listening on {addr}{}", key.0);
                            failed.remove(&key);
                            open.insert(key, task);
                        }
                        Err(e) => {
                            if !failed.contains_key(&key) {
                                error!("stream: cannot listen on {addr}{}: {e}", key.0);
                            }
                            failed.insert(key, Instant::now());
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

/// The transport of a stream port.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
enum Proto {
    Tcp,
    Udp,
}

/// Shown after a port in logs: nothing for TCP, " (udp)".
impl std::fmt::Display for Proto {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(match self {
            Proto::Tcp => "",
            Proto::Udp => " (udp)",
        })
    }
}

struct Shared {
    store: Store,
    dns: Arc<DnsCache>,
    acceptor: Option<Arc<SslAcceptor>>,
    fallback_sni: Option<String>,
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
    let start = Start::now();
    let Some((mut client, sni, raw)) = open(client, local, peer, shared).await else {
        count("", "tls_error");
        return;
    };
    let sni = match modes().mode(local.port()) {
        Mode::Plain => sni,
        _ => sni.or_else(|| shared.fallback_sni.clone()),
    };
    // Only what the connection needs outlives this: a long connection must
    // not keep the whole configuration revision it started with.
    let mut read = Vec::new();
    let preread = Preread::Stream(&mut *client, &mut read);
    let admitted = admit(
        &shared.store.load_full(),
        local,
        peer,
        sni.as_deref(),
        preread,
        &start,
    )
    .await;
    let Some(mut a) = admitted else {
        return;
    };
    let route_id = a.route_id.clone();
    let balancer = a.balancer.clone();
    let mut totals = Totals {
        bytes_received: read.len() as u64,
        ..Default::default()
    };
    if !read.is_empty() {
        // what the plugins read goes first
        client = Box::new(hello::Rewind::new(read, client));
    }
    if !a.ctx.delay.is_zero() {
        tokio::time::sleep(a.ctx.delay).await;
    }
    // Encrypted bytes go on as they are.
    let connected = connect(&balancer, a.key.as_deref(), &shared.dns, !raw).await;
    totals.upstream_addr = connected.tried.clone();
    let Some((upstream, connect_time)) = connected.stream else {
        warn!("stream route {route_id}: no upstream node reachable");
        count(&route_id, "upstream_error");
        a.log(local, peer, &start, Proto::Tcp, 502, totals);
        return;
    };
    totals.upstream_connect_time = Some(connect_time);
    let idle = idle(&balancer);
    metrics().stream_active.inc();
    let relayed = relay(client, upstream, idle).await;
    metrics().stream_active.dec();
    count(
        &route_id,
        if relayed.idle {
            "idle_timeout"
        } else {
            "proxied"
        },
    );
    totals.bytes_received += relayed.client_read;
    totals.bytes_sent = relayed.client_written;
    totals.upstream_bytes_sent = relayed.upstream_written;
    totals.upstream_bytes_received = relayed.upstream_read;
    a.log(local, peer, &start, Proto::Tcp, 200, totals);
    // limit-conn's counts are released here, with ctx.
    drop(a);
}

/// When a connection or session started.
pub(crate) struct Start {
    wall: f64,
    at: Instant,
}

impl Start {
    fn now() -> Self {
        Start {
            wall: std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap_or_default()
                .as_secs_f64(),
            at: Instant::now(),
        }
    }
}

/// What a connection or session moved, for the log phase.
#[derive(Default)]
pub(crate) struct Totals {
    bytes_sent: u64,
    bytes_received: u64,
    upstream_bytes_sent: u64,
    upstream_bytes_received: u64,
    /// The nodes tried, "a:1, b:2" (nginx's `upstream_addr`).
    upstream_addr: Option<String>,
    upstream_connect_time: Option<f64>,
}

/// How long a connection or a UDP session may go without a byte moving:
/// the longer of the upstream's `send` and `read` timeouts, else nginx's
/// `proxy_timeout`.
fn idle(b: &Balancer) -> Duration {
    match (b.timeouts.send, b.timeouts.read) {
        (None, None) => IDLE_TIMEOUT,
        (x, y) => x.max(y).unwrap_or(IDLE_TIMEOUT),
    }
}

/// nginx's `preread_timeout`: time to send the ClientHello.
const PREREAD_TIMEOUT: Duration = Duration::from_secs(30);
/// nginx's `ssl_handshake_timeout`.
const HANDSHAKE_TIMEOUT: Duration = Duration::from_secs(60);

/// The connection as the route will see it, by the port's TLS mode: the
/// stream (decrypted when the gateway terminates TLS), the server name
/// asked for, and whether the bytes are still encrypted. `None` when TLS
/// failed.
async fn open(
    mut client: TcpStream,
    local: SocketAddr,
    peer: SocketAddr,
    shared: &Shared,
) -> Option<(Box<dyn Io>, Option<String>, bool)> {
    let mode = modes().mode(local.port());
    if mode == Mode::Plain {
        return Some((Box::new(client), None, false));
    }
    if mode == Mode::Tls {
        let s = terminate(client, shared).await?;
        let sni = servername(&s);
        return Some((Box::new(s), sni, false));
    }
    let read = tokio::time::timeout(PREREAD_TIMEOUT, hello::read(&mut client)).await;
    let (bytes, hello) = match read {
        Ok(Ok(r)) => r,
        Ok(Err(e)) => {
            debug!("stream: reading the ClientHello of {peer}: {e}");
            return None;
        }
        Err(_) => {
            debug!("stream: no ClientHello from {peer} in time");
            return None;
        }
    };
    let sni = match hello {
        hello::Hello::Tls(sni) => sni.map(|s| crate::tls::normalize_sni(&s)),
        _ => None,
    };
    let client = hello::Rewind::new(bytes, client);
    let pass = mode == Mode::Passthrough || {
        let cfg = shared.store.load();
        let name = sni.as_deref().or(shared.fallback_sni.as_deref());
        cfg.stream
            .find(local, peer, name)
            .is_some_and(|r| r.passthrough)
    };
    if pass {
        return Some((Box::new(client), sni, true));
    }
    let s = terminate(client, shared).await?;
    let sni = servername(&s);
    Some((Box::new(s), sni, false))
}

/// The TLS handshake with the client.
async fn terminate<S: AsyncRead + AsyncWrite + Unpin>(
    s: S,
    shared: &Shared,
) -> Option<tokio_openssl::SslStream<S>> {
    let acceptor = shared.acceptor.as_ref()?;
    let ssl = openssl::ssl::Ssl::new(acceptor.context()).ok()?;
    let mut s = tokio_openssl::SslStream::new(ssl, s).ok()?;
    match tokio::time::timeout(HANDSHAKE_TIMEOUT, Pin::new(&mut s).accept()).await {
        Ok(Ok(())) => {
            let group = crate::tls::negotiated_group(s.ssl()).unwrap_or_default();
            metrics()
                .tls_handshakes
                .with_label_values(&[s.ssl().version_str(), &group])
                .inc();
            // a session resumed from another server name skipped the check
            let sni = servername(&s);
            let named = sni.clone().or_else(|| shared.fallback_sni.clone());
            let client = named.and_then(|n| shared.store.load().tls.lookup(&n)?.client.clone());
            if client.is_some() {
                let tls = crate::tls::ClientTls::of(s.ssl(), sni, client);
                if !tls.verified() {
                    debug!("stream: client certificate: {}", tls.verify());
                    return None;
                }
            }
            Some(s)
        }
        Ok(Err(e)) => {
            debug!("stream: TLS handshake: {e}");
            None
        }
        Err(_) => None,
    }
}

fn servername<S>(s: &tokio_openssl::SslStream<S>) -> Option<String> {
    s.ssl()
        .servername(openssl::ssl::NameType::HOST_NAME)
        .map(crate::tls::normalize_sni)
}

/// What the plugins may read of the client before its upstream gets it.
enum Preread<'a> {
    /// A connection: what is read is kept here, to be sent on first.
    Stream(&'a mut dyn Io, &'a mut Vec<u8>),
    /// The datagram that opens a UDP session.
    Datagram(&'a [u8]),
}

/// Finds the connection's route and runs its plugins; `None` when the
/// connection is to be closed.
async fn admit(
    cfg: &crate::engine::Compiled,
    local: SocketAddr,
    peer: SocketAddr,
    sni: Option<&str>,
    mut preread: Preread<'_>,
    start: &Start,
) -> Option<Admitted> {
    let Some(route) = cfg.stream.find(local, peer, sni) else {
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
    let proto = match preread {
        Preread::Stream(..) => Proto::Tcp,
        Preread::Datagram(_) => Proto::Udp,
    };
    let mut a = Admitted {
        route_id: route.id.clone(),
        service_id: route.service_id.clone(),
        loggers: route
            .plugins
            .iter()
            .filter(|p| LOGGERS.contains(&p.name()))
            .cloned()
            .collect(),
        balancer,
        ctx: PluginCtx {
            server_addr: Some(local),
            remote_port: Some(peer.port()),
            plugin_metadata: cfg.plugin_metadata.clone(),
            ..Default::default()
        },
        key: None,
    };
    let headers = http::HeaderMap::new();
    let ip = peer.ip().to_string();
    let req = request(&route.id, route.service_id.as_deref(), &headers, &ip);
    // mqtt-proxy runs at its priority, 1000: after ip-restriction and
    // limit-conn, so a refused client is closed without being waited for
    let mut mqtt_pending = route.mqtt.as_ref();
    let mut refused = None;
    for p in &route.plugins {
        if p.priority() <= 1000 {
            if let Some(m) = mqtt_pending.take() {
                if !mqtt_check(m, &mut preread, &mut a.ctx, &route.id, peer).await {
                    refused = Some(503);
                    break;
                }
            }
        }
        if let Outcome::Reply(r) = p.access(&req, &mut a.ctx, &cfg.consumers) {
            debug!(
                "stream route {}: {} refused {peer} ({})",
                route.id,
                p.name(),
                r.status
            );
            count(&route.id, "refused");
            refused = Some(r.status);
            break;
        }
    }
    if refused.is_none() {
        if let Some(m) = mqtt_pending {
            if !mqtt_check(m, &mut preread, &mut a.ctx, &route.id, peer).await {
                refused = Some(503);
            }
        }
    }
    if let Some(code) = refused {
        debug!("stream route {}: closing {peer} ({code})", route.id);
        let totals = Totals {
            bytes_received: match &preread {
                Preread::Stream(_, read) => read.len() as u64,
                Preread::Datagram(d) => d.len() as u64,
            },
            ..Default::default()
        };
        // APISIX closes a refused session with ngx.exit(1): nginx logs
        // status 1, whatever code the plugin gave
        a.log(local, peer, start, proto, REFUSED, totals);
        return None;
    }
    // traffic-split's choice
    if let Some(b) = a.ctx.upstream.take() {
        a.balancer = b;
    }
    a.key = a.balancer.hash_key(&req, &a.ctx);
    a.ctx.plugin_metadata = Default::default();
    Some(a)
}

/// `mqtt-proxy`: reads and checks the CONNECT packet, and sets
/// `mqtt_client_id`; false when the connection is to be closed.
async fn mqtt_check(
    conf: &mqtt::Conf,
    preread: &mut Preread<'_>,
    ctx: &mut PluginCtx,
    route: &str,
    peer: SocketAddr,
) -> bool {
    let checked = match preread {
        Preread::Stream(s, buf) => tokio::time::timeout(PREREAD_TIMEOUT, mqtt::read(s, buf, conf))
            .await
            .unwrap_or_else(|_| Err("no CONNECT packet in time".into())),
        Preread::Datagram(d) => d
            .get(..5)
            .ok_or_else(|| "datagram too short".to_string())
            .and_then(mqtt::packet_len)
            .and_then(|n| {
                let packet = d.get(..n).ok_or("datagram too short")?;
                mqtt::check(packet, conf)
            }),
    };
    match checked {
        Ok(id) => {
            ctx.mqtt_client_id = id;
            true
        }
        Err(e) => {
            debug!("stream route {route}: mqtt-proxy closes {peer}: {e}");
            count(route, "refused");
            false
        }
    }
}

/// A connection or UDP session let through: its route's id and upstream,
/// the plugins' context (delay, held counts), the key of a `chash`
/// upstream, and the plugins that log it when it ends.
struct Admitted {
    route_id: String,
    service_id: Option<String>,
    loggers: Vec<PluginRef>,
    balancer: Arc<Balancer>,
    ctx: PluginCtx,
    key: Option<String>,
}

/// A connection as the plugins see it.
fn request<'a>(
    route_id: &'a str,
    service_id: Option<&'a str>,
    headers: &'a http::HeaderMap,
    ip: &'a str,
) -> RequestInfo<'a> {
    RequestInfo {
        method: "",
        path: "",
        query: None,
        host: "",
        headers,
        client_ip: ip,
        https: false,
        http10: false,
        route_id,
        service_id,
    }
}

impl Admitted {
    /// The log phase: the loggers get the connection or session as it
    /// ended, with nginx's `status` (200, or the code that closed it).
    fn log(
        &mut self,
        local: SocketAddr,
        peer: SocketAddr,
        start: &Start,
        proto: Proto,
        status: u16,
        t: Totals,
    ) {
        if crate::logstore::enabled() {
            let headers = http::HeaderMap::new();
            let ip = peer.ip().to_canonical().to_string();
            let req = request(&self.route_id, self.service_id.as_deref(), &headers, &ip);
            let sni = crate::vars::get("ssl_server_name", &req, &self.ctx).map(|v| v.into_owned());
            let time_ns = crate::logstore::Record::nanos(start.wall);
            crate::logstore::record(crate::logstore::Record {
                time_ns,
                id: crate::logstore::Record::new_id(time_ns),
                kind: "stream".into(),
                route_id: Some(self.route_id.clone()),
                service_id: self.service_id.clone(),
                host: sni,
                status,
                client_ip: ip,
                protocol: match proto {
                    Proto::Tcp => "TCP",
                    Proto::Udp => "UDP",
                }
                .into(),
                upstream_addr: t.upstream_addr.clone(),
                latency_ms: start.at.elapsed().as_secs_f64() * 1000.0,
                request_bytes: t.bytes_received,
                response_bytes: t.bytes_sent,
                ..Default::default()
            });
        }
        if self.loggers.is_empty() {
            return;
        }
        self.ctx.served = Some(Box::new(plugins::observability::Served {
            status,
            bytes_sent: t.bytes_sent,
            upstream_addr: t.upstream_addr,
            upstream_connect_time: t.upstream_connect_time,
            start: start.wall,
            request_time: start.at.elapsed().as_secs_f64(),
            server_addr: local.ip().to_canonical().to_string(),
            server_port: local.port(),
            remote_port: Some(peer.port()),
            stream: Some(plugins::observability::StreamServed {
                protocol: match proto {
                    Proto::Tcp => "TCP",
                    Proto::Udp => "UDP",
                },
                bytes_received: t.bytes_received,
                upstream_bytes_sent: t.upstream_bytes_sent,
                upstream_bytes_received: t.upstream_bytes_received,
            }),
            ..Default::default()
        }));
        let headers = http::HeaderMap::new();
        let ip = peer.ip().to_canonical().to_string();
        let loggers = std::mem::take(&mut self.loggers);
        let mut ctx = std::mem::take(&mut self.ctx);
        {
            let req = request(&self.route_id, self.service_id.as_deref(), &headers, &ip);
            for p in &loggers {
                p.log(&req, &mut ctx);
            }
        }
        self.ctx = ctx;
        self.loggers = loggers;
    }
}

/// Connects to a node of the upstream, trying others when that fails.
/// `tls`: whether the upstream's `tls` scheme applies (not to bytes passed
/// through still encrypted).
async fn connect(b: &Balancer, key: Option<&str>, dns: &DnsCache, tls: bool) -> Connected {
    let started = Instant::now();
    let mut tried = Vec::new();
    let mut addrs: Vec<String> = Vec::new();
    while let Some(node) = b.pick_keyed(key, &tried) {
        tried.push(node.clone());
        let attempt_start = Instant::now();
        let timeout = b.timeouts.connect.unwrap_or(CONNECT_TIMEOUT);
        let addrs = &mut addrs;
        let attempt = async {
            let addr = dns.resolve(&node.host, node.port).await?;
            addrs.push(addr.to_string());
            let tcp = TcpStream::connect(addr).await?;
            let _ = tcp.set_nodelay(true);
            if !(b.tls && tls) {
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
                return Connected {
                    stream: Some((s, attempt_start.elapsed().as_secs_f64())),
                    tried: Some(addrs.join(", ")),
                };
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
    Connected {
        stream: None,
        tried: (!addrs.is_empty()).then(|| addrs.join(", ")),
    }
}

/// The upstream connection and its connect time, and the addresses tried.
struct Connected {
    stream: Option<(Box<dyn Io>, f64)>,
    tried: Option<String>,
}

/// What a relay moved, and whether it ended for being idle.
#[derive(Debug, Default)]
struct Relayed {
    idle: bool,
    client_read: u64,
    client_written: u64,
    upstream_read: u64,
    upstream_written: u64,
}

/// Copies both ways until both sides are done, or nothing moved for
/// `idle`.
async fn relay(client: Box<dyn Io>, upstream: Box<dyn Io>, idle: Duration) -> Relayed {
    let start = Instant::now();
    let last = Arc::new(AtomicU64::new(0));
    let mut client = Tracked::new(client, start, last.clone());
    let mut upstream = Tracked::new(upstream, start, last.clone());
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
    let idle = tokio::select! {
        r = tokio::io::copy_bidirectional(&mut client, &mut upstream) => {
            if let Err(e) = r {
                debug!("stream: relay ended: {e}");
            }
            false
        }
        _ = watch => true,
    };
    Relayed {
        idle,
        client_read: client.read,
        client_written: client.written,
        upstream_read: upstream.read,
        upstream_written: upstream.written,
    }
}

/// A stream that counts its bytes and notes when they last moved.
struct Tracked<S> {
    inner: S,
    start: Instant,
    last: Arc<AtomicU64>,
    read: u64,
    written: u64,
}

impl<S> Tracked<S> {
    fn new(inner: S, start: Instant, last: Arc<AtomicU64>) -> Self {
        Tracked {
            inner,
            start,
            last,
            read: 0,
            written: 0,
        }
    }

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
            self.read += (buf.filled().len() - before) as u64;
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
        if let Poll::Ready(Ok(n)) = r {
            if n > 0 {
                self.written += n as u64;
                self.touch();
            }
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
        let modes = Modes {
            ports: Ports::parse(ports).unwrap(),
            ..Default::default()
        };
        routes_with(v, &modes)
    }

    fn routes_with(v: Value, modes: &Modes) -> (Routes, Vec<String>) {
        let s = Snapshot::from_json(&v.to_string()).unwrap();
        let upstreams: plugins::Upstreams = s
            .upstreams
            .iter()
            .filter_map(|u| u.id.as_deref().map(|id| (id, u)))
            .collect();
        let services = s.services.iter().map(|x| (x.id.as_str(), x)).collect();
        let mut warnings = Vec::new();
        let r = compile_with(&s, &upstreams, &services, modes, &mut warnings);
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
        let find =
            |local: &str, peer: &str| r.find(addr(local), addr(peer), None).map(|r| r.id.as_str());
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
        assert!(errors[4].contains("remote_addr"), "{}", errors[4]);
        assert_eq!(warnings.len(), 5);
        // the route stays: its port's connections do not fall to another route
        assert_eq!(
            r.find(addr("127.0.0.1:9100"), addr("127.0.0.1:1"), None)
                .unwrap()
                .id,
            "redis"
        );
    }

    #[test]
    fn routes_that_cannot_match_on_their_port_are_warned_of() {
        let up = json!({"nodes": {"127.0.0.1:1": 1}});
        let modes = Modes {
            ports: Ports::parse("9100-9199").unwrap(),
            tls: Ports::parse("9110-9119").unwrap(),
            passthrough: Ports::parse("9120-9129").unwrap(),
            udp: Ports::parse("9130-9139").unwrap(),
        };
        let (r, warnings) = routes_with(
            json!({"stream_routes": [
                {"id": "plain-sni", "server_port": 9100, "sni": "db.example", "upstream": up},
                {"id": "far", "server_port": 5432, "upstream": up},
                {"id": "tls-sni", "server_port": 9110, "sni": "db.example", "upstream": up},
                {"id": "pass-sni", "server_port": 9120, "sni": "db.example", "upstream": up},
                {"id": "tls-pass", "server_port": 9110, "tls_passthrough": true, "upstream": up},
                {"id": "udp", "server_port": 9130,
                 "upstream": {"scheme": "udp", "nodes": {"127.0.0.1:1": 1}}},
                {"id": "udp-tls", "server_port": 9131,
                 "upstream": {"scheme": "tls", "nodes": {"127.0.0.1:1": 1}}}
            ]}),
            &modes,
        );
        assert_eq!(r.routes.len(), 7, "kept: a fixed listener may take them");
        assert!(r.routes.iter().all(|r| r.error.is_none()));
        assert_eq!(warnings.len(), 4, "{warnings:?}");
        assert!(warnings[3].contains("udp-tls: its upstream speaks TLS"));
        assert!(warnings[0].contains("plain-sni: sni matches TLS connections only"));
        assert!(
            warnings[1].contains("server_port 5432 is not in --stream-ports or --stream-udp-ports")
        );
        assert!(warnings[2].contains("tls-pass: tls_passthrough needs port 9110"));
        assert_eq!(modes.mode(9100), Mode::Plain);
        assert_eq!(modes.mode(9110), Mode::Tls);
        assert_eq!(modes.mode(9120), Mode::Passthrough);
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

    #[test]
    fn server_names_choose_routes_before_addresses() {
        let up = json!({"nodes": {"127.0.0.1:1": 1}});
        let (r, warnings) = routes(
            json!({"stream_routes": [
                {"id": "plain", "server_port": 9100, "upstream": up},
                {"id": "wild", "server_port": 9100, "sni": "*.example.com", "upstream": up},
                {"id": "deep-wild", "server_port": 9100, "snis": ["*.db.example.com"], "upstream": up},
                {"id": "office", "server_port": 9100, "sni": "db.example.com",
                 "remote_addr": "10.0.0.0/8", "upstream": up},
                {"id": "exact", "server_port": 9100, "snis": ["DB.example.com", "other.test"],
                 "tls_passthrough": true, "upstream": up},
                {"id": "any", "server_port": 9100, "sni": "*", "upstream": up}
            ]}),
            "9100-9199",
        );
        assert_eq!(warnings.len(), 5, "sni on a plain port: {warnings:?}");
        let find = |sni: Option<&str>, peer: &str| {
            r.find(addr("127.0.0.1:9100"), addr(peer), sni)
                .map(|r| r.id.as_str())
        };
        // exact names first, in configuration order, by address
        assert_eq!(find(Some("db.example.com"), "10.1.1.1:1"), Some("office"));
        assert_eq!(find(Some("db.example.com"), "192.168.0.1:1"), Some("exact"));
        assert_eq!(find(Some("other.test"), "192.168.0.1:1"), Some("exact"));
        assert!(r.routes[4].passthrough);
        // then wildcards, the longest first: '*.x' takes any depth, as
        // APISIX's stream router (unlike certificates)
        assert_eq!(
            find(Some("a.db.example.com"), "1.1.1.1:1"),
            Some("deep-wild")
        );
        assert_eq!(find(Some("a.b.example.com"), "1.1.1.1:1"), Some("wild"));
        assert_eq!(find(Some("example.org"), "1.1.1.1:1"), Some("any"));
        // no server name: the routes without one
        assert_eq!(find(None, "1.1.1.1:1"), Some("plain"));
    }

    #[tokio::test]
    async fn relay_closes_idle_connections() {
        let (client, mut far_client) = pair().await;
        let (upstream, _far_upstream) = pair().await;
        let started = Instant::now();
        let relayed = tokio::spawn(relay(
            Box::new(client),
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
        let relayed = relayed.await.unwrap();
        assert!(relayed.idle, "closed for being idle");
        assert_eq!((relayed.client_read, relayed.upstream_written), (3, 3));
        assert!(started.elapsed() >= Duration::from_millis(500));
    }

    async fn pair() -> (TcpStream, TcpStream) {
        let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let a = TcpStream::connect(l.local_addr().unwrap()).await.unwrap();
        let (b, _) = l.accept().await.unwrap();
        (b, a)
    }
}
