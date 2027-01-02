// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The control plane source: one gRPC `Watch` stream to the control plane,
//! which answers with this data plane's environment configuration, then with
//! every new revision. The data plane is known by its client certificate.
//!
//! TLS is the proxy's own OpenSSL (vendored, static), TLS 1.3 only, with the
//! hybrid post-quantum X25519MLKEM768 preferred; only the control plane's CA
//! is trusted, never the system's.
//!
//! The last snapshot received can be kept in a cache file, so that a data
//! plane restarted while the control plane is unreachable still serves its
//! last configuration. The credentials of secret managers are never written
//! to it: they live in memory only. With `--control-plane-cache-start=refuse`
//! the cache is never served at startup: only a snapshot received and
//! applied in this run starts the data plane, and the cache is only
//! migrated to this version's form.
//!
//! The control plane also streams the GeoIP database it keeps (`WatchGeoip`),
//! unless the gateway reads its own file (`--geoip-database`): it is checked,
//! installed and kept beside the cache, for a restart without the control
//! plane.

use crate::config::Snapshot;
use crate::engine::compile;
use crate::metrics::metrics;
use crate::plans::{Grant, Lease, Pair};
use crate::provider::{publish_with, Compose, Store};
use arc_swap::ArcSwap;
use hyper_util::rt::TokioIo;
use log::{error, info, warn};
use openssl::ssl::{SslConnector, SslFiletype, SslMethod, SslVersion};
use openssl::x509::store::X509StoreBuilder;
use openssl::x509::X509;
use pb::config_discovery_client::ConfigDiscoveryClient;
use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;
use std::collections::BTreeSet;
use std::path::PathBuf;
use std::pin::Pin;
use std::sync::mpsc::SyncSender;
use std::sync::Arc;
use std::time::Duration;
use tokio::time::Instant;
use tonic::transport::{Channel, Endpoint, Uri};

pub mod pb {
    tonic::include_proto!("fuseone.controlplane.v1");
}

/// Where the control plane is and how to reach it.
#[derive(Debug, Clone)]
pub struct ControlPlane {
    /// `host:port`.
    pub endpoint: String,
    /// The name the server certificate must carry; default: the endpoint's host.
    pub server_name: Option<String>,
    /// The control plane's CA, the only one trusted.
    pub ca: PathBuf,
    /// This data plane's certificate and key.
    pub cert: PathBuf,
    pub key: PathBuf,
    /// TLS key exchange groups, OpenSSL syntax, most preferred first.
    pub groups: String,
    /// Where to keep the last snapshot received.
    pub cache: Option<PathBuf>,
    /// How long to wait for the control plane at startup before falling back
    /// to the cache.
    pub startup_timeout: Duration,
    /// How long a report to the control plane may take (what is served,
    /// the health of the nodes). [`REPORT_TIMEOUT`] unless testing.
    pub report_timeout: Duration,
    /// Take the GeoIP database from the control plane.
    pub geoip: bool,
    /// What a start does with the cache when no snapshot came in time.
    pub cache_start: CacheStart,
    /// Announce `api-plans`: take the plan kinds, their access leases, and
    /// confirm the access generation applied.
    pub plans: bool,
}

/// What a start supports beyond the control plane's capabilities:
/// `--control-plane-cache-start=refuse`. The image label names it; a stream
/// announces it when its process runs that way, so the control plane takes
/// an adhered API's traffic only to gateways that never start from their
/// cache without it.
pub const CACHE_START_REFUSE_CAPABILITY: &str = "cache-start-refuse";

/// What a plans stream reports while an earlier configuration remains in
/// its cache: the cache could be neither replaced nor removed, so a start
/// without the control plane could serve it.
/// Identifiable, and never a path or the system's error: those go to the
/// gateway's own log.
pub const CACHE_UNSAFE_ERROR: &str =
    "cache: an earlier configuration remains in the cache, which could be neither replaced nor removed";

/// What a start does with the cache when the control plane sent no
/// snapshot that could be applied before the startup deadline.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, clap::ValueEnum)]
pub enum CacheStart {
    /// Serve the cache.
    #[default]
    Serve,
    /// Fail the start: only a snapshot received and applied in this run
    /// starts the data plane. The cache is still migrated, never served.
    Refuse,
}

/// Snapshots up to this size are accepted (tonic's default is 4 MiB).
const MAX_SNAPSHOT: usize = 256 << 20;
/// GeoIP databases up to this size are accepted.
const MAX_GEOIP: u64 = 512 << 20;
const MAX_BACKOFF: Duration = Duration::from_secs(30);
const TIMED_OUT: &str = "timed out";

impl ControlPlane {
    /// The TLS client: TLS 1.3, this data plane's certificate, and only the
    /// control plane's CA trusted (`SslConnector` would also trust the
    /// system's).
    fn connector(&self) -> Result<SslConnector, String> {
        let e = |what: &str, path: &std::path::Path| {
            let what = what.to_string();
            let path = path.display().to_string();
            move |err: openssl::error::ErrorStack| format!("{what} {path}: {err}")
        };
        let mut b = SslConnector::builder(SslMethod::tls_client()).map_err(|e| e.to_string())?;
        b.set_min_proto_version(Some(SslVersion::TLS1_3))
            .map_err(|e| e.to_string())?;
        let pem = std::fs::read(&self.ca)
            .map_err(|err| format!("control plane CA {}: {err}", self.ca.display()))?;
        let mut store = X509StoreBuilder::new().map_err(|e| e.to_string())?;
        let cas = X509::stack_from_pem(&pem).map_err(e("control plane CA", &self.ca))?;
        if cas.is_empty() {
            return Err(format!(
                "control plane CA {}: no certificate",
                self.ca.display()
            ));
        }
        for ca in cas {
            store
                .add_cert(ca)
                .map_err(e("control plane CA", &self.ca))?;
        }
        b.set_cert_store(store.build());
        b.set_certificate_chain_file(&self.cert)
            .map_err(e("data plane certificate", &self.cert))?;
        b.set_private_key_file(&self.key, SslFiletype::PEM)
            .map_err(e("data plane key", &self.key))?;
        b.check_private_key()
            .map_err(e("data plane key does not match", &self.cert))?;
        b.set_groups_list(&self.groups)
            .map_err(|err| format!("TLS groups {}: {err}", self.groups))?;
        b.set_alpn_protos(b"\x02h2").map_err(|e| e.to_string())?;
        Ok(b.build())
    }

    fn server_name(&self) -> String {
        if let Some(name) = &self.server_name {
            return name.clone();
        }
        let host = self
            .endpoint
            .rsplit_once(':')
            .map_or(&*self.endpoint, |(h, _)| h);
        host.trim_start_matches('[')
            .trim_end_matches(']')
            .to_string()
    }

    /// An HTTP/2 channel over OpenSSL. It connects lazily and reconnects
    /// with every new stream.
    fn channel(&self, connector: Arc<SslConnector>) -> Result<Channel, String> {
        let endpoint = self.endpoint.clone();
        let name = self.server_name();
        // The scheme only labels requests: TLS is done by the connector.
        let channel = Endpoint::from_shared(format!("http://{}", self.endpoint))
            .map_err(|e| format!("control plane endpoint {}: {e}", self.endpoint))?
            .connect_timeout(Duration::from_secs(10))
            .http2_keep_alive_interval(Duration::from_secs(30))
            .keep_alive_timeout(Duration::from_secs(20))
            .keep_alive_while_idle(true)
            .connect_with_connector_lazy(tower::service_fn(move |_: Uri| {
                let (connector, endpoint, name) =
                    (connector.clone(), endpoint.clone(), name.clone());
                async move {
                    let tcp = tokio::net::TcpStream::connect(&endpoint).await?;
                    tcp.set_nodelay(true)?;
                    let ssl = connector
                        .configure()
                        .and_then(|c| c.into_ssl(&name))
                        .map_err(std::io::Error::other)?;
                    let mut tls =
                        tokio_openssl::SslStream::new(ssl, tcp).map_err(std::io::Error::other)?;
                    Pin::new(&mut tls)
                        .connect()
                        .await
                        .map_err(std::io::Error::other)?;
                    Ok::<_, std::io::Error>(TokioIo::new(tls))
                }
            }));
        Ok(channel)
    }
}

/// The last snapshot without inline manager credentials.
#[derive(Serialize, Deserialize)]
struct Cached {
    revision: u64,
    environment: String,
    config: Box<RawValue>,
    // References and file-backed managers are still usable offline.
    #[serde(default, skip_serializing_if = "BTreeSet::is_empty")]
    unavailable_managers: BTreeSet<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    bound_consumers: Vec<BoundConsumer>,
    /// The routes bound to plans and the plan kinds, which the cache keeps
    /// out of `config`: there, each bound route is a stub that answers 503.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    plan_state: Option<Box<RawValue>>,
    /// The access generation of the plan kinds in `config`, and the lease
    /// of this revision and generation: written with the configuration
    /// they are of, never apart from it.
    #[serde(default, skip_serializing_if = "is_zero")]
    access_generation: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    lease: Option<CachedLease>,
}

fn is_zero(n: &u64) -> bool {
    *n == 0
}

/// A lease as the cache keeps it: the grant, and when it was received.
#[derive(Serialize, Deserialize, Clone, Debug, PartialEq)]
struct CachedLease {
    #[serde(flatten)]
    grant: Grant,
    received_at_unix_ms: i64,
    #[serde(default)]
    boot_id: String,
    #[serde(default)]
    boot_ms: Option<i64>,
    #[serde(default)]
    binding: Option<[u8; 32]>,
}

fn boot_id() -> Option<String> {
    let raw = std::fs::read_to_string("/proc/sys/kernel/random/boot_id").ok()?;
    let id = uuid::Uuid::parse_str(raw.trim()).ok()?;
    (!id.is_nil()).then(|| id.to_string())
}

// Local consistency check over the node's public TLS identity, the stored
// snapshot after redaction, and the original receipt. This is not a MAC:
// the cache directory must remain private and trusted.
fn cache_node(cp: &ControlPlane) -> Option<[u8; 32]> {
    if !cp.plans || cp.cache.is_none() {
        return None;
    }
    let cert = openssl::sha::sha256(&std::fs::read(&cp.cert).ok()?);
    let ca = openssl::sha::sha256(&std::fs::read(&cp.ca).ok()?);
    Some(openssl::sha::sha256(&[cert, ca].concat()))
}

impl Cached {
    fn binding(&self, l: &CachedLease, node: &[u8; 32]) -> Option<[u8; 32]> {
        let data = serde_json::to_vec(&(
            node,
            self.revision,
            &self.environment,
            &self.config,
            &self.unavailable_managers,
            &self.bound_consumers,
            &self.plan_state,
            self.access_generation,
            &l.grant,
            l.received_at_unix_ms,
            &l.boot_id,
            l.boot_ms,
        ))
        .ok()?;
        Some(openssl::sha::sha256(&data))
    }

    fn bind(&self, l: &Lease, node: &[u8; 32]) -> Option<CachedLease> {
        let mut saved = CachedLease {
            grant: l.grant().clone(),
            received_at_unix_ms: l.received_at_ms(),
            boot_id: boot_id()?,
            boot_ms: Some(l.boot_ms?),
            binding: None,
        };
        saved.binding = Some(self.binding(&saved, node)?);
        Some(saved)
    }

    fn matches_binding(&self, l: &CachedLease, node: &[u8; 32]) -> bool {
        l.binding.is_some()
            && l.binding == self.binding(l, node)
            && boot_id().as_ref() == Some(&l.boot_id)
    }
}

/// A consumer carrying a service binding, which the cache keeps out of
/// `config`, and where it was in the consumers list: a data plane of an
/// earlier version, which does not enforce the binding, reads `config`
/// alone (unknown fields are ignored).
#[derive(Serialize, Deserialize)]
struct BoundConsumer {
    index: usize,
    consumer: Box<RawValue>,
}

/// Whether a consumer, as written, carries a service binding, valid or not.
fn carries_binding(c: &serde_json::Value) -> bool {
    c.get("labels")
        .and_then(|l| l.as_object())
        .is_some_and(|l| {
            l.contains_key(crate::plugins::SERVICE_LABEL)
                || l.contains_key(crate::plugins::SUBSCRIPTION_LABEL)
        })
}

/// Whether its binding names a service.
fn names_a_service(c: &serde_json::Value) -> bool {
    c.get("labels")
        .and_then(|l| l.get(crate::plugins::SERVICE_LABEL))
        .and_then(|s| s.as_str())
        .is_some_and(|s| !s.trim().is_empty())
}

impl Cached {
    /// The configuration with the bound consumers in their places. Those
    /// whose binding names no service are left out.
    #[cfg(test)]
    fn joined(&self) -> Result<String, String> {
        self.joined_with(true)
    }

    /// The configuration, with the bound routes and plan kinds in it when
    /// `plans`: without them, the stubs are served.
    fn joined_with(&self, plans: bool) -> Result<String, String> {
        let with_plans = plans && self.plan_state.is_some();
        if self.bound_consumers.is_empty() && !with_plans {
            return Ok(self.config.get().to_string());
        }
        let mut v: serde_json::Value =
            serde_json::from_str(self.config.get()).map_err(|e| e.to_string())?;
        let config = v
            .as_object_mut()
            .ok_or("the cached configuration is not an object")?;
        if with_plans {
            Self::merge_plans(config, self.plan_state()?)?;
        }
        if self.bound_consumers.is_empty() {
            return Ok(v.to_string());
        }
        let list = config
            .entry("consumers")
            .or_insert_with(|| serde_json::Value::Array(Vec::new()));
        if list.is_null() {
            *list = serde_json::Value::Array(Vec::new());
        }
        let list = list
            .as_array_mut()
            .ok_or("the cached consumers are not a list")?;
        self.merge_bound(list);
        Ok(v.to_string())
    }

    fn merge_bound(&self, list: &mut Vec<serde_json::Value>) {
        if self.bound_consumers.is_empty() {
            return;
        }
        let mut bound: Vec<&BoundConsumer> = self.bound_consumers.iter().collect();
        bound.sort_by_key(|b| b.index);
        let mut plain = std::mem::take(list).into_iter();
        let mut dropped = 0;
        for b in bound {
            // Indices refer to the original list, including omitted entries.
            // Consume the gap once instead of shifting the tail at each insert.
            let gap = b.index.saturating_sub(list.len() + dropped);
            list.extend(plain.by_ref().take(gap));
            match serde_json::from_str::<serde_json::Value>(b.consumer.get()) {
                Ok(c) if names_a_service(&c) => list.push(c),
                _ => dropped += 1,
            }
        }
        list.extend(plain);
        if dropped > 0 {
            warn!("the config cache holds {dropped} bound consumers whose binding names no service: they are left out");
        }
    }

    /// Moves the bound consumers written in `config`, as earlier versions
    /// cached them, to `bound_consumers`. Returns whether there were any.
    fn separate_bound(&mut self) -> Result<bool, String> {
        let mut v: serde_json::Value =
            serde_json::from_str(self.config.get()).map_err(|e| e.to_string())?;
        let Some(list) = v.get_mut("consumers").and_then(|c| c.as_array_mut()) else {
            return Ok(false);
        };
        if !list.iter().any(carries_binding) {
            return Ok(false);
        }
        self.merge_bound(list);
        let mut bound = Vec::new();
        let mut dropped = 0;
        for c in std::mem::take(list) {
            if !carries_binding(&c) {
                list.push(c);
            } else if names_a_service(&c) {
                let index = list.len() + bound.len();
                let consumer = RawValue::from_string(c.to_string()).map_err(|e| e.to_string())?;
                bound.push(BoundConsumer { index, consumer });
            } else {
                dropped += 1;
            }
        }
        if dropped > 0 {
            warn!("omitted {dropped} consumers without a usable service binding from the config cache");
        }
        self.config = RawValue::from_string(v.to_string()).map_err(|e| e.to_string())?;
        self.bound_consumers = bound;
        Ok(true)
    }
}

/// What a stub keeps of a route bound to plans, as the control plane
/// writes stubs: what selects the route's traffic, its identity, labels
/// and binding.
const STUB_MATCH: &[&str] = &[
    "id",
    "name",
    "desc",
    "uri",
    "uris",
    "host",
    "hosts",
    "methods",
    "vars",
    "remote_addr",
    "remote_addrs",
    "priority",
    "status",
    "filter_func",
    "labels",
    "plan_binding",
];

/// What makes a route reach something other than its own plugins.
const STUB_REACH: &[&str] = &[
    "service_id",
    "upstream",
    "upstream_id",
    "plugin_config_id",
    "script",
];

/// The kinds a data plane of an earlier version must not read.
const PLAN_KINDS: &[&str] = &["plan_manifests", "plans", "plan_access"];

/// The plugins of a stub. A stub reaches nothing (no service, upstream or
/// plugin config): fuseone-gw, of any version, compiles it as a route in
/// error ("no upstream") that stays in its router, and answers each call
/// on it with a plain 503 before any plugin runs; a gateway that does not
/// enforce plans never reaches the API's backend, and the route's traffic
/// never falls through to a broader route. This `fault-injection` abort
/// is a second layer, for a reader that would run a route's plugins
/// without an upstream: it answers 503 with its body.
fn stub_plugins() -> serde_json::Value {
    serde_json::json!({"fault-injection": {"abort": {"http_status": 503,
        "body": "{\"error_msg\":\"this API needs a gateway that enforces plans\"}"}}})
}

fn is_stub(route: &serde_json::Value) -> bool {
    route.as_object().is_some_and(|r| {
        STUB_REACH.iter().all(|k| !r.contains_key(*k)) && r.get("plugins") == Some(&stub_plugins())
    })
}

/// The stub of a bound route: it matches what the route matches, with
/// its service's hosts when it names none, and reaches nothing.
fn plan_stub(
    route: &serde_json::Map<String, serde_json::Value>,
    services: &[serde_json::Value],
) -> serde_json::Value {
    let mut stub: serde_json::Map<String, serde_json::Value> = STUB_MATCH
        .iter()
        .filter_map(|k| route.get(*k).map(|v| (k.to_string(), v.clone())))
        .collect();
    if !route.contains_key("host") && !route.contains_key("hosts") {
        let service = route.get("service_id").and_then(|id| {
            services
                .iter()
                .find(|s| s.get("id").is_some_and(|sid| same_id(sid, id)))
        });
        for k in ["host", "hosts"] {
            if let Some(v) = service.and_then(|s| s.get(k)) {
                stub.insert(k.into(), v.clone());
            }
        }
    }
    stub.insert("plugins".into(), stub_plugins());
    serde_json::Value::Object(stub)
}

/// Ids are written as strings or numbers.
fn same_id(a: &serde_json::Value, b: &serde_json::Value) -> bool {
    let text = |v: &serde_json::Value| match v {
        serde_json::Value::String(s) => Some(s.clone()),
        serde_json::Value::Number(n) => Some(n.to_string()),
        _ => None,
    };
    text(a).is_some_and(|a| Some(a) == text(b))
}

/// The part of a configuration that bound routes and plans are: kept in
/// the cache apart from `config`.
#[derive(Serialize, Deserialize, Default)]
struct PlanState {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    routes: Vec<BoundRoute>,
    #[serde(default, skip_serializing_if = "serde_json::Map::is_empty")]
    kinds: serde_json::Map<String, serde_json::Value>,
}

/// A route bound to plans and its place in the routes list, where
/// `config` holds its stub.
#[derive(Serialize, Deserialize)]
struct BoundRoute {
    index: usize,
    route: serde_json::Value,
}

impl Cached {
    fn plan_state(&self) -> Result<PlanState, String> {
        match &self.plan_state {
            Some(raw) => serde_json::from_str(raw.get()).map_err(|e| e.to_string()),
            None => Ok(PlanState::default()),
        }
    }

    /// Puts the bound routes in their places and the plan kinds back.
    fn merge_plans(
        config: &mut serde_json::Map<String, serde_json::Value>,
        state: PlanState,
    ) -> Result<(), String> {
        const MISMATCH: &str = "the cached bound routes do not match the cached configuration";
        if !state.routes.is_empty() {
            let list = config
                .get_mut("routes")
                .and_then(|l| l.as_array_mut())
                .ok_or(MISMATCH)?;
            for b in state.routes {
                let place = list.get_mut(b.index).ok_or(MISMATCH)?;
                let same = is_stub(place)
                    && matches!((place.get("id"), b.route.get("id")), (Some(a), Some(r)) if same_id(a, r));
                if !same {
                    return Err(MISMATCH.into());
                }
                *place = b.route;
            }
        }
        for (k, v) in state.kinds {
            config.entry(k).or_insert(v);
        }
        Ok(())
    }

    /// Moves the routes bound to plans written in `config` to
    /// `plan_state`, leaving their stubs in their places, and the plan
    /// kinds with them. Returns whether there were any.
    fn separate_plans(&mut self) -> Result<bool, String> {
        let mut v: serde_json::Value =
            serde_json::from_str(self.config.get()).map_err(|e| e.to_string())?;
        let Some(config) = v.as_object_mut() else {
            return Ok(false);
        };
        let bound = |r: &serde_json::Value| r.get("plan_binding").is_some() && !is_stub(r);
        let routes = config
            .get("routes")
            .and_then(|l| l.as_array())
            .is_some_and(|l| l.iter().any(bound));
        let kinds = PLAN_KINDS.iter().any(|k| config.contains_key(*k));
        if !routes && !kinds {
            return Ok(false);
        }
        // What was split before goes back first: nothing is lost.
        Self::merge_plans(config, self.plan_state()?)?;
        let services = match config.get("services") {
            Some(serde_json::Value::Array(s)) => s.clone(),
            _ => Vec::new(),
        };
        let mut state = PlanState::default();
        if let Some(list) = config.get_mut("routes").and_then(|l| l.as_array_mut()) {
            for (index, r) in list.iter_mut().enumerate() {
                if !bound(r) {
                    continue;
                }
                let Some(route) = r.as_object() else {
                    continue;
                };
                let stub = plan_stub(route, &services);
                let route = std::mem::replace(r, stub);
                state.routes.push(BoundRoute { index, route });
            }
        }
        for k in PLAN_KINDS {
            if let Some(kind) = config.remove(*k) {
                state.kinds.insert(k.to_string(), kind);
            }
        }
        self.plan_state = if state.routes.is_empty() && state.kinds.is_empty() {
            None
        } else {
            let text = serde_json::to_string(&state).map_err(|e| e.to_string())?;
            Some(RawValue::from_string(text).map_err(|e| e.to_string())?)
        };
        self.config = RawValue::from_string(v.to_string()).map_err(|e| e.to_string())?;
        Ok(true)
    }
}

/// Follows the control plane: what it sent last, and what is served.
struct Follower {
    compose: Compose,
    store: Store,
    cache: Option<PathBuf>,
    /// The control plane revision received last.
    known: u64,
    environment: String,
    received: Option<Snapshot>,
    // On a plans Watch, a rejected delivery can have exactly the same
    // counters as the snapshot retained for local certificate refreshes.
    received_is_latest: bool,
    served: Option<Snapshot>,
    /// The gateway's own revision, counting what it served.
    revision: u64,
    /// The control plane revision served (0: none yet).
    serving: u64,
    /// The last revision refused since one was served, and why.
    refused: Option<(u64, String)>,
    /// What of the revision served could not be built.
    errors: Vec<String>,
    /// The certificates of the revision received left out for want of a key.
    skipped: Vec<String>,
    /// Whether a GeoIP database was installed when the served one was built.
    geoip_built: bool,
    /// Whether `api-plans` is announced.
    plans: bool,
    /// The access generation received last, and the lease taken for it
    /// and `known`.
    generation: u64,
    lease: Option<Arc<Lease>>,
    /// The environment a lease was last taken for: (name, id).
    lease_environment: Option<(String, String)>,
    cache_node: Option<[u8; 32]>,
    // Only the last successful write by this follower can be renewed.
    cache_binding: Option<[u8; 32]>,
    /// The access generation of what is served, applied whole with its
    /// plan protection (0: none).
    served_generation: u64,
    /// `--control-plane-cache-start=refuse`: announced on each stream.
    refuse_start: bool,
    /// A lease came with the snapshot received last and was not taken (a
    /// clock off by more than the bound, a build that failed): asked for
    /// again on a new Watch, since nothing is confirmed without it.
    missed_grant: bool,
    /// On a plans stream, what the cache could take neither in place of an
    /// earlier configuration nor by removing it: until it is written (or
    /// the earlier one removed), the access generation is not confirmed.
    unsafe_cache: Option<PendingCache>,
}

/// A snapshot the cache is still to take.
#[derive(Debug, Clone)]
struct PendingCache {
    revision: u64,
    environment: String,
    text: String,
    generation: u64,
}

/// What a data plane tells the control plane it serves.
#[derive(Debug, Clone, PartialEq)]
struct Report {
    // Each full plans snapshot clears the CP's ACK, even for the same
    // pair. Only deduplicate refreshes within one delivery. Local only.
    delivery: u64,
    /// The stream of the Watch call whose snapshot it answers.
    stream: String,
    serving: u64,
    refused: Option<(u64, String)>,
    errors: Vec<String>,
    /// The GeoIP database in use.
    geoip: Option<crate::geoip::InUse>,
    /// The access generation served, applied whole with its plan protection.
    generation: u64,
}

/// The errors a report carries, and the length of each: enough to say which
/// resources and why, never a message the size of a configuration.
const REPORT_ERRORS: usize = 50;
const REPORT_ERROR_LEN: usize = 512;

/// `s` cut to at most `max` bytes, on a character boundary.
fn clip(s: &str, max: usize) -> String {
    if s.len() <= max {
        return s.to_string();
    }
    let mut end = max - '…'.len_utf8();
    while !s.is_char_boundary(end) {
        end -= 1;
    }
    format!("{}…", &s[..end])
}

impl Follower {
    fn report(&self, stream: &str, delivery: u64) -> Report {
        Report {
            delivery,
            stream: stream.to_string(),
            serving: self.serving,
            refused: self.refused.clone(),
            errors: self
                .errors
                .iter()
                .cloned()
                .chain(
                    self.unsafe_cache
                        .is_some()
                        .then(|| CACHE_UNSAFE_ERROR.to_string()),
                )
                .collect(),
            geoip: crate::geoip::in_use(),
            // Confirmed only with the lease taken: a lease this clock
            // refused leaves the snapshot served but the adhesion waited for.
            generation: if self.refused.is_none()
                && self.unsafe_cache.is_none()
                && self
                    .lease
                    .as_ref()
                    .is_some_and(|l| Some(l.grant().pair()) == self.received_pair())
            {
                self.served_generation
            } else {
                0
            },
        }
    }

    /// The pair of what was received last, on a plans stream.
    fn received_pair(&self) -> Option<Pair> {
        self.plans.then_some(Pair {
            revision: self.known,
            generation: self.generation,
        })
    }

    // Trust the first usable grant on the authenticated channel. A slug
    // change alone cannot authorize a different UUID.
    fn environment_fits(&self, name: &str, id: &str) -> bool {
        !name.trim().is_empty()
            && self
                .lease_environment
                .as_ref()
                .is_none_or(|(n, i)| n == name && i == id)
    }

    /// The first lease a snapshot carries, when it can be taken: of the
    /// snapshot's pair, its environment, and a clock close enough.
    fn first_lease(&self, snap: &pb::ConfigSnapshot) -> Option<Arc<Lease>> {
        let l = snap
            .lease
            .as_ref()
            .filter(|_| self.plans && !snap.stream.trim().is_empty())?;
        let grant = grant_of(l);
        let pair = Pair {
            revision: snap.revision,
            generation: snap.access_generation,
        };
        if grant.pair() != pair {
            warn!(
                "a lease of revision {} generation {} came with revision {} generation {}: not taken",
                grant.config_revision, grant.access_generation, pair.revision, pair.generation
            );
            return None;
        }
        if !self.environment_fits(&snap.environment, &grant.environment_id) {
            warn!(
                "a lease of another environment came with revision {}: not taken",
                snap.revision
            );
            return None;
        }
        match Lease::live(grant, crate::plans::wall_ms(), std::time::Instant::now()) {
            Ok(l) => Some(Arc::new(l)),
            Err(e) => {
                error!("the lease of revision {} is not taken: {e}", snap.revision);
                None
            }
        }
    }

    /// Takes a renewal sent alone: of the pair served and received, on
    /// this stream. Anything else is ignored.
    async fn renew(&mut self, snap: &pb::ConfigSnapshot, stream: &str) {
        let Some(l) = snap.lease_renewal.as_ref().filter(|_| self.plans) else {
            return;
        };
        if !snap.config.is_empty()
            || snap.revision != 0
            || snap.lease.is_some()
            || snap.access_generation != 0
        {
            warn!("a lease renewal came with a configuration: ignored");
            return;
        }
        if stream.is_empty() || snap.stream != stream || snap.environment != self.environment {
            warn!("a lease renewal of another stream: ignored");
            return;
        }
        let grant = grant_of(l);
        if self.lease.is_none()
            || self.refused.is_some()
            || !self.errors.is_empty()
            || self.unsafe_cache.is_some()
            || !self.store.load().access.ready()
        {
            return;
        }
        let served = self.store.load().access.pair();
        if Some(grant.pair()) != self.received_pair() || Some(grant.pair()) != served {
            warn!(
                "a lease renewal of revision {} generation {} is not of what is served: ignored",
                grant.config_revision, grant.access_generation
            );
            return;
        }
        if !self.environment_fits(&self.environment, &grant.environment_id) {
            warn!("a lease renewal of another environment: ignored");
            return;
        }
        if self.lease.as_ref().is_some_and(|c| {
            c.grant() == &grant || c.grant().issued_at_unix_ms > grant.issued_at_unix_ms
        }) {
            warn!("a repeated or stale renewal: ignored");
            return;
        }
        let lease = match Lease::live(grant, crate::plans::wall_ms(), std::time::Instant::now()) {
            Ok(l) => Arc::new(l),
            Err(e) => {
                error!("the lease renewal is not taken: {e}");
                return;
            }
        };
        if let (Some(path), Some(node), Some(expected)) =
            (&self.cache, &self.cache_node, self.cache_binding)
        {
            match renew_cache(path, &self.environment, &lease, node, expected).await {
                Ok(next) => self.cache_binding = Some(next),
                Err(e) => warn!(
                    "writing the lease renewal to the config cache {}: {e}; the cache keeps the earlier lease",
                    path.display()
                ),
            }
        }
        self.lease = Some(lease);
        self.install_lease();
    }

    /// Puts the lease held in what is served, when that is of the pair
    /// received; what is served of an earlier pair keeps its own.
    fn install_lease(&mut self) {
        let built = self.store.load();
        let pair = self.received_pair();
        if pair.is_some() && built.access.pair() == pair && built.access.ready() {
            built.access.install(self.lease.clone());
            self.served_generation = self.generation;
            if let Some(l) = &self.lease {
                self.lease_environment =
                    Some((self.environment.clone(), l.grant().environment_id.clone()));
            }
        } else {
            self.served_generation = 0;
            self.lease = None;
        }
    }

    /// Takes a snapshot from the control plane (or the cache) and serves it.
    async fn accept(
        &mut self,
        revision: u64,
        environment: &str,
        config: &[u8],
        cached_omissions: Option<&BTreeSet<String>>,
        generation: u64,
        lease: Option<Arc<Lease>>,
    ) -> Result<(), String> {
        if self.plans
            && self
                .lease_environment
                .as_ref()
                .is_some_and(|(name, _)| name != environment)
        {
            return Err("environment changed; re-provision this data plane".into());
        }
        let text =
            std::str::from_utf8(config).map_err(|e| format!("snapshot is not UTF-8: {e}"))?;
        let mut snapshot = Snapshot::from_json(text)?;
        let (generation, lease) = if self.plans {
            (generation, lease)
        } else {
            (0, None)
        };
        if self.plans && snapshot.plan_manifests.is_some() {
            snapshot.access_pair = Some(Pair {
                revision,
                generation,
            });
            snapshot.access_environment = environment.to_string();
        }
        // An earlier control plane can still send a subscription without
        // a usable service. Apply the cache rule to the live revision too.
        let count = snapshot.consumers.len();
        snapshot
            .consumers
            .retain(|c| match c.labels.get(crate::plugins::SERVICE_LABEL) {
                Some(name) => !name.trim().is_empty(),
                None => !c.labels.contains_key(crate::plugins::SUBSCRIPTION_LABEL),
            });
        let dropped = count - snapshot.consumers.len();
        if dropped > 0 {
            warn!(
                "revision {revision}: omitted {dropped} consumers without a usable service binding"
            );
        }
        // The control plane opens the certificate keys the console recorded
        // (sealed in Postgres). A certificate without a PEM key (none was
        // recorded, or the control plane could not open it) cannot be served.
        // PEM, or a secret reference resolved later (as the resolver reads it)
        let usable = |k: &String| {
            let k = k.trim_start();
            k.starts_with("-----BEGIN") || crate::secrets::is_ref(k)
        };
        let mut skipped = Vec::new();
        snapshot.ssls.retain(|s| {
            let ok = s.key.as_ref().is_some_and(usable)
                || (!s.keys.is_empty() && s.keys.iter().all(usable));
            if !ok {
                skipped.push(s.id.clone());
            }
            ok
        });
        if !skipped.is_empty() {
            warn!(
                "revision {revision}: skipping certificates of the control plane without a usable key: {} (is GATEWAY_CONFIG_KEY set on the backend and the control plane?)",
                skipped.join(", ")
            );
        }
        if let Some(omitted) = cached_omissions {
            snapshot.secrets.retain(|m| !omitted.contains(&m.id));
        } else if !self.plans {
            self.save_snapshot(revision, environment, text, generation)
                .await;
        }
        info!("control plane revision {revision} of environment {environment}");
        self.skipped = skipped
            .iter()
            .map(|id| format!("ssl {id}: no usable key (is GATEWAY_CONFIG_KEY set on the backend and the control plane?)"))
            .collect();
        self.known = revision;
        self.environment = environment.to_string();
        self.received = Some(snapshot);
        self.received_is_latest = true;
        self.generation = generation;
        self.lease = lease;
        let result = self.refresh().await;
        if result.is_err() {
            self.lease = None;
            self.served_generation = 0;
        }
        if self.plans && cached_omissions.is_none() {
            // Preserve the existing cache migration/invalidation policy.
            // A failed composition or broken set cannot leave a grant.
            self.save_snapshot(revision, environment, text, generation)
                .await;
        }
        result
    }

    async fn save_snapshot(
        &mut self,
        revision: u64,
        environment: &str,
        text: &str,
        generation: u64,
    ) {
        self.cache_binding = None;
        if let Some(path) = &self.cache {
            match write_cache(
                path,
                revision,
                environment,
                text,
                generation,
                self.lease.as_deref().zip(self.cache_node.as_ref()),
            )
            .await
            {
                Ok(binding) => {
                    self.cache_binding = binding;
                    self.unsafe_cache = None;
                }
                Err(e) => {
                    self.unsafe_cache = None;
                    // The cache in place holds an earlier revision: a start
                    // without the control plane must not serve it (a key since
                    // removed, or bound consumers an earlier version reads).
                    // What was received is served all the same.
                    match tokio::fs::remove_file(path).await {
                        Ok(()) => warn!(
                            "writing the config cache {}: {e}; the previous cache was removed",
                            path.display()
                        ),
                        Err(r) if r.kind() == std::io::ErrorKind::NotFound => {
                            warn!("writing the config cache {}: {e}", path.display())
                        }
                        Err(r) => {
                            error!(
                                "writing the config cache {}: {e}, and the previous cache could not be removed ({r}): a start without the control plane would serve an earlier revision; remove it{}",
                                path.display(),
                                if self.plans { "; the access generation is not confirmed until the cache is written" } else { "" }
                            );
                            if self.plans {
                                self.unsafe_cache = Some(PendingCache {
                                    revision,
                                    environment: environment.to_string(),
                                    text: text.to_string(),
                                    generation,
                                });
                            }
                        }
                    }
                }
            }
        }
    }

    /// Tries again what the cache could not take, when an earlier
    /// configuration remains in it: written, or that one removed, the
    /// access generation is confirmed again. Quiet while it still fails.
    async fn retry_cache(&mut self) {
        let (Some(pending), Some(path)) = (self.unsafe_cache.clone(), self.cache.clone()) else {
            return;
        };
        match write_cache(
            &path,
            pending.revision,
            &pending.environment,
            &pending.text,
            pending.generation,
            self.lease.as_deref().zip(self.cache_node.as_ref()),
        )
        .await
        {
            Ok(binding) => {
                self.cache_binding = binding;
                self.unsafe_cache = None;
                info!("the config cache {} is written again", path.display());
            }
            Err(_) => {
                if tokio::fs::remove_file(&path).await.is_ok() {
                    self.unsafe_cache = None;
                    warn!(
                        "the config cache {} still cannot be written; the earlier one was removed",
                        path.display()
                    );
                }
            }
        }
    }

    /// Serves what was received, with the certificate directory read again.
    async fn refresh(&mut self) -> Result<(), String> {
        let Some(received) = &self.received else {
            return Ok(());
        };
        let snapshot = self.compose.apply(received.clone()).await?;
        self.serving = self.known;
        metrics().control_plane_revision.set(self.known as i64);
        // Only this delivery can withdraw its refusal, including a
        // successful retry after compose failed. A new Watch after a
        // restore can also legitimately deliver a lower revision.
        let current = if self.plans {
            self.received_is_latest
        } else {
            self.refused.as_ref().is_some_and(|(r, _)| *r <= self.known)
        };
        if current {
            self.refused = None;
        }
        // geoip-restriction is built only with a database: the first one
        // from the control plane may come after the configuration
        let geoip = crate::geoip::installed();
        if self.served.as_ref() != Some(&snapshot) || geoip != self.geoip_built {
            self.revision += 1;
            // The lease of the pair received goes in before the swap: a
            // call never finds this plan set without it.
            let (pair, lease) = (self.received_pair(), self.lease.clone());
            publish_with(&self.store, &snapshot, self.revision, |built| {
                if pair.is_some() && built.access.pair() == pair && built.access.ready() {
                    built.access.install(lease);
                }
            });
            metrics().config_reloads.with_label_values(&["ok"]).inc();
            self.served = Some(snapshot);
            self.geoip_built = geoip;
        }
        self.install_lease();
        // The certificates left out change on their own, without a new
        // build: what is reported is made again each time
        let built = self.store.load();
        self.errors = self
            .skipped
            .iter()
            .chain(&built.warnings)
            .take(REPORT_ERRORS)
            .map(|e| clip(e, REPORT_ERROR_LEN))
            .collect();
        Ok(())
    }

    /// Why a start without a snapshot applied in this run fails: the
    /// cache is migrated, never served. Says nothing of what the cache or
    /// a refused revision holds.
    async fn refuse_cache(&self, endpoint: &str, why: &str) -> String {
        let refused = match &self.refused {
            Some((revision, _)) => format!(", revision {revision} refused"),
            None => String::new(),
        };
        let cache = match self.migrate_cache().await {
            Ok(_) => String::new(),
            Err(e) => {
                let path = self.cache.as_deref().unwrap_or(std::path::Path::new(""));
                format!(
                    "; the cache migration is pending ({}: {e}). Do not start an earlier version until the file is replaced or removed with the node stopped",
                    path.display()
                )
            }
        };
        format!(
            "control plane {endpoint}: no revision applied before the startup deadline ({why}{refused}); the cache is not served (--control-plane-cache-start=refuse){cache}"
        )
    }

    /// Moves the cache of an earlier version to this version's form
    /// without serving it, as a start that serves it would: bound
    /// consumers and routes bound to plans apart, credentials out. Follows no link, opens no special
    /// file, and removes nothing: a file it cannot rewrite stays as it was.
    /// Returns whether it rewrote the file.
    async fn migrate_cache(&self) -> Result<bool, String> {
        let Some(path) = &self.cache else {
            return Ok(false);
        };
        let Some(text) = read_regular(path)? else {
            return Ok(false);
        };
        const UNREADABLE: &str = "it is not a cache this version reads";
        let mut cached: Cached = serde_json::from_str(&text).map_err(|_| UNREADABLE)?;
        let moved = cached.separate_bound().map_err(|_| UNREADABLE)?
            | cached.separate_plans().map_err(|_| UNREADABLE)?;
        let stripped = cached.strip_credentials().map_err(|_| UNREADABLE)?;
        if !(moved || stripped) {
            return Ok(false);
        }
        persist_cache(path, &cached, TmpFile::Keep)
            .await
            .map_err(|e| format!("it could not be rewritten ({e})"))?;
        info!(
            "{}: migrated to this version's form, not served",
            path.display()
        );
        Ok(true)
    }

    /// Serves the cache, if there is one. Returns whether it did.
    async fn load_cache(&mut self) -> Result<bool, String> {
        let Some(path) = self.cache.clone() else {
            return Ok(false);
        };
        let text = match tokio::fs::read_to_string(&path).await {
            Ok(t) => t,
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(false),
            Err(e) => return Err(format!("{}: {e}", path.display())),
        };
        let mut cached: Cached =
            serde_json::from_str(&text).map_err(|e| format!("{}: {e}", path.display()))?;
        // Older data planes wrote inline credentials, and bound consumers in
        // the configuration an earlier version reads. Migrate the file even
        // when the control plane is unavailable on the first start after upgrade.
        let moved = cached.separate_bound()? | cached.separate_plans()?;
        let stripped = cached.strip_credentials()?;
        if moved || stripped {
            if let Err(e) = persist_cache(&path, &cached, TmpFile::Replace).await {
                if moved {
                    // An earlier version started next would serve them
                    // without their binding: neither serve nor keep it.
                    let removed = match tokio::fs::remove_file(&path).await {
                        Ok(()) => "it was removed".to_string(),
                        Err(r) => format!("it could not be removed ({r}): remove it before starting an earlier version"),
                    };
                    return Err(format!(
                        "{}: a cache of an earlier version holds bound consumers or routes bound to plans and could not be rewritten ({e}); {removed}",
                        path.display()
                    ));
                }
                warn!(
                    "could not migrate {}: {e}. The old cache may still contain credentials",
                    path.display()
                );
            }
        }
        if !cached.unavailable_managers.is_empty() {
            warn!(
                "serving cached revision {} with {} secret managers unavailable until the control plane returns",
                cached.revision, cached.unavailable_managers.len()
            );
        }
        let config = cached.joined_with(self.plans)?;
        let lease = cached.lease.clone().filter(|_| self.plans).and_then(|l| {
            if l.grant.pair()
                != (Pair {
                    revision: cached.revision,
                    generation: cached.access_generation,
                })
            {
                warn!(
                    "the config cache holds a lease of another revision or generation: not taken"
                );
                return None;
            }
            if !cached.matches_binding(&l, self.cache_node.as_ref()?) {
                warn!("the cached lease does not match this boot, node or configuration");
                return None;
            }
            match Lease::resume(l.grant, l.received_at_unix_ms, l.boot_ms?) {
                Ok(l) => Some(Arc::new(l)),
                Err(e) => {
                    error!("the cached lease is not taken: {e}");
                    None
                }
            }
        });
        self.accept(
            cached.revision,
            &cached.environment,
            config.as_bytes(),
            Some(&cached.unavailable_managers),
            cached.access_generation,
            lease,
        )
        .await?;
        Ok(true)
    }
}

/// The credential fields of each secret manager type (a manager's id is
/// `<type>/<name>`), as the control plane seals them in Postgres.
const MANAGER_CREDENTIALS: &[(&str, &[&[&str]])] = &[
    ("vault", &[&["token"]]),
    ("aws", &[&["secret_access_key"], &["session_token"]]),
    ("gcp", &[&["auth_config", "private_key"]]),
];

impl Cached {
    /// Keep references and non-sensitive settings. Remember exactly which
    /// managers must wait for a full snapshot before they can fetch again.
    fn strip_credentials(&mut self) -> Result<bool, String> {
        let mut v: serde_json::Value =
            serde_json::from_str(self.config.get()).map_err(|e| e.to_string())?;
        let Some(managers) = v.get_mut("secrets").and_then(|s| s.as_array_mut()) else {
            return Ok(false);
        };
        let mut changed = false;
        for m in managers {
            let Some(id) = m.get("id").and_then(|i| i.as_str()) else {
                continue;
            };
            let Some((kind, _)) = id.split_once('/') else {
                continue;
            };
            let Some((_, paths)) = MANAGER_CREDENTIALS.iter().find(|(k, _)| *k == kind) else {
                continue;
            };
            let id = id.to_owned();
            for path in *paths {
                let (last, parents) = path.split_last().expect("a path has a field");
                let holder = parents
                    .iter()
                    .try_fold(&mut *m, |cur, p| cur.get_mut(*p))
                    .and_then(|h| h.as_object_mut());
                if let Some(holder) = holder {
                    let reference = holder
                        .get(*last)
                        .and_then(|x| x.as_str())
                        .is_some_and(crate::secrets::is_ref);
                    if !reference && holder.remove(*last).is_some() {
                        self.unavailable_managers.insert(id.clone());
                        changed = true;
                    }
                }
            }
        }
        if changed {
            self.config = RawValue::from_string(v.to_string()).map_err(|e| e.to_string())?;
        }
        Ok(changed)
    }
}

/// Writes the cache atomically: a crash never leaves half a file. The
/// credentials of secret managers are left out: a data plane restarted
/// while the control plane is away serves the cache, but its managers
/// fetch nothing until the control plane sends them again. The bound
/// consumers, the routes bound to plans and the plan kinds are kept apart
/// from `config`, out of an earlier version's reach: there, each bound
/// route is a stub that answers 503.
async fn write_cache(
    path: &std::path::Path,
    revision: u64,
    environment: &str,
    config: &str,
    access_generation: u64,
    lease: Option<(&Lease, &[u8; 32])>,
) -> Result<Option<[u8; 32]>, String> {
    let mut cached = Cached {
        revision,
        environment: environment.to_string(),
        config: RawValue::from_string(config.to_owned()).map_err(|e| e.to_string())?,
        unavailable_managers: BTreeSet::new(),
        bound_consumers: Vec::new(),
        plan_state: None,
        access_generation,
        lease: None,
    };
    cached.separate_bound()?;
    cached.separate_plans()?;
    cached.strip_credentials()?;
    cached.lease = lease.and_then(|(l, node)| cached.bind(l, node));
    persist_cache(path, &cached, TmpFile::Replace).await?;
    Ok(cached.lease.and_then(|l| l.binding))
}

fn grant_of(l: &pb::AccessLease) -> Grant {
    Grant {
        environment_id: l.environment_id.clone(),
        config_revision: l.config_revision,
        access_generation: l.access_generation,
        issued_at_unix_ms: l.issued_at_unix_ms,
        not_after_unix_ms: l.not_after_unix_ms,
    }
}

/// Writes a renewal in the cache, only when the cache holds the
/// configuration it is of: never a lease apart from its configuration.
async fn renew_cache(
    path: &std::path::Path,
    environment: &str,
    lease: &Lease,
    node: &[u8; 32],
    expected: [u8; 32],
) -> Result<[u8; 32], String> {
    let text = read_regular(path)?.ok_or("cache unavailable")?;
    let mut cached: Cached = serde_json::from_str(&text).map_err(|e| e.to_string())?;
    let pair = Pair {
        revision: cached.revision,
        generation: cached.access_generation,
    };
    if pair != lease.grant().pair() || cached.environment != environment {
        return Err("the cache holds another revision, generation or environment".into());
    }
    let previous = cached.lease.as_ref().ok_or("missing initial lease")?;
    if previous.binding != Some(expected) || !cached.matches_binding(previous, node) {
        return Err("cache contents changed".into());
    }
    let next = cached.bind(lease, node).ok_or("cannot bind renewal")?;
    let binding = next.binding.ok_or("missing cache binding")?;
    cached.lease = Some(next);
    persist_cache(path, &cached, TmpFile::Replace).await?;
    Ok(binding)
}

/// What a write does with a temporary file already there.
#[derive(Clone, Copy, PartialEq)]
enum TmpFile {
    /// Remove it: one a crash left behind.
    Replace,
    /// Keep it, and fail.
    Keep,
}

async fn persist_cache(
    path: &std::path::Path,
    cached: &Cached,
    tmp_file: TmpFile,
) -> Result<(), String> {
    let body = serde_json::to_vec(cached).map_err(|e| e.to_string())?;
    let tmp = path.with_extension("tmp");
    // It holds certificate keys: readable by this user only.
    if tmp_file == TmpFile::Replace {
        let _ = tokio::fs::remove_file(&tmp).await;
    }
    let mut file = tokio::fs::OpenOptions::new()
        .write(true)
        .create_new(true)
        .mode(0o600)
        .open(&tmp)
        .await
        .map_err(|e| e.to_string())?;
    tokio::io::AsyncWriteExt::write_all(&mut file, &body)
        .await
        .map_err(|e| e.to_string())?;
    file.sync_all().await.map_err(|e| e.to_string())?;
    tokio::fs::rename(&tmp, path)
        .await
        .map_err(|e| e.to_string())
}

/// A regular file's text; `None` when there is nothing at `path`. A link,
/// even a broken one, or a special file (a FIFO would block the start) is
/// refused, and the file is checked again once open.
fn read_regular(path: &std::path::Path) -> Result<Option<String>, String> {
    use std::io::Read;
    use std::os::unix::fs::OpenOptionsExt;
    match std::fs::symlink_metadata(path) {
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(e) => return Err(format!("it cannot be inspected ({})", e.kind())),
        Ok(m) if !m.file_type().is_file() => return Err("it is not a regular file".into()),
        Ok(_) => {}
    }
    let mut file = std::fs::OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK)
        .open(path)
        .map_err(|e| match e.raw_os_error() {
            Some(libc::ELOOP) => "it is not a regular file".to_string(),
            _ => format!("it cannot be read ({})", e.kind()),
        })?;
    let regular = file.metadata().map(|m| m.is_file()).unwrap_or(false);
    if !regular {
        return Err("it is not a regular file".into());
    }
    let mut text = String::new();
    file.read_to_string(&mut text)
        .map_err(|e| format!("it cannot be read ({})", e.kind()))?;
    Ok(Some(text))
}

fn hostname() -> String {
    std::env::var("HOSTNAME")
        .ok()
        .or_else(|| std::fs::read_to_string("/proc/sys/kernel/hostname").ok())
        .map(|h| h.trim().to_string())
        .unwrap_or_default()
}

/// Until the first snapshot is served: where to say so, and by when.
struct Startup {
    ready: SyncSender<Result<(), String>>,
    deadline: Instant,
}

/// One Watch stream, followed until it ends. Returns whether a snapshot came.
async fn watch(
    channel: Channel,
    report_timeout: Duration,
    f: &mut Follower,
    tick: &mut tokio::time::Interval,
    startup: &mut Option<Startup>,
) -> (bool, String) {
    let deadline = startup.as_ref().map(|s| s.deadline);
    let until_deadline = async {
        match deadline {
            Some(d) => tokio::time::sleep_until(d).await,
            None => std::future::pending().await,
        }
    };
    tokio::pin!(until_deadline);

    let mut client = ConfigDiscoveryClient::new(channel).max_decoding_message_size(MAX_SNAPSHOT);
    let request = pb::WatchRequest {
        known_revision: f.known,
        version: env!("CARGO_PKG_VERSION").to_string(),
        hostname: hostname(),
        stream_ports: crate::stream::allowed().to_string(),
        capabilities: crate::plugins::CAPABILITIES
            .iter()
            .copied()
            .chain(f.plans.then_some(crate::plans::CAPABILITY))
            .chain(f.refuse_start.then_some(CACHE_START_REFUSE_CAPABILITY))
            .map(|c| c.to_string())
            .collect(),
    };
    // Reports go on their own task: a slow control plane never holds the
    // next snapshot back. Ended with this stream.
    let (reports, latest) = tokio::sync::watch::channel(None);
    let _reporter = AbortOnDrop(tokio::spawn(report_loop(
        client.clone(),
        latest,
        report_timeout,
    )));
    let mut stream = tokio::select! {
        r = client.watch(request) => match r {
            Ok(r) => r.into_inner(),
            Err(e) => return (false, describe(&e)),
        },
        _ = &mut until_deadline => return (false, TIMED_OUT.into()),
    };
    let mut got = false;
    // This call's stream, as its snapshots name it: the reports of this
    // call give it back, and it ends with the call.
    let mut stream_id = String::new();
    let mut delivery = 0u64;
    let mut renewable = false;
    // Since when a lease offered was not taken.
    let mut missed_at: Option<Instant> = None;
    loop {
        tokio::select! {
            msg = stream.message() => match msg {
                Ok(Some(snap)) if snap.lease_renewal.is_some() => {
                    // Never a configuration: nothing is built or reported,
                    // and it does not count as a snapshot.
                    if renewable {
                        f.renew(&snap, &stream_id).await;
                    } else if f.plans && got && !stream_id.is_empty() && snap.stream == stream_id
                        && snap.lease_renewal.as_ref().is_some_and(|l| Some(grant_of(l).pair()) == f.received_pair())
                    {
                        // A grant missed due to clock skew or a failed build
                        // requires a fresh full snapshot on a new Watch.
                        return (got, "renewal without an initial grant".into());
                    }
                }
                Ok(Some(snap)) => {
                    if f.plans {
                        if got && stream_id != snap.stream {
                            return (got, "stream identity changed".into());
                        }
                        f.received_is_latest = false;
                        delivery = delivery.wrapping_add(1);
                        renewable = false;
                    }
                    got = true;
                    stream_id.clone_from(&snap.stream);
                    let offered = f.plans && snap.lease.is_some();
                    let result = if f.plans && f.lease_environment.is_some() && snap.lease.as_ref()
                        .is_some_and(|l| !f.environment_fits(&snap.environment, &l.environment_id))
                    {
                        Err("lease environment changed".into())
                    } else {
                        let lease = f.first_lease(&snap);
                        f.accept(snap.revision, &snap.environment, &snap.config, None, snap.access_generation, lease).await
                    };
                    f.missed_grant = offered && f.lease.is_none();
                    missed_at = f.missed_grant.then(Instant::now);
                    match result {
                        Ok(()) => {
                            renewable = f.lease.is_some();
                            if let Some(s) = startup.take() {
                                let _ = s.ready.send(Ok(()));
                            }
                        }
                        Err(e) => {
                            error!("control plane revision {} not served, keeping the last one: {e}", snap.revision);
                            metrics().config_reloads.with_label_values(&["error"]).inc();
                            f.refused = Some((snap.revision, e));
                        }
                    }
                    reports.send_replace(Some(f.report(&stream_id, delivery)));
                }
                Ok(None) => return (got, "the control plane ended the stream".into()),
                Err(e) => return (got, describe(&e)),
            },
            _ = tick.tick() => {
                if f.missed_grant && missed_at.is_some_and(|at| at.elapsed() >= MISSED_GRANT_RETRY) {
                    return (got, "a lease offered was not taken: asking for a new one".into());
                }
                f.retry_cache().await;
                if let Err(e) = f.refresh().await {
                    error!("config refresh failed, keeping revision {}: {e}", f.revision);
                    metrics().config_reloads.with_label_values(&["error"]).inc();
                }
                if got {
                    reports.send_if_modified(|r| {
                        let now = Some(f.report(&stream_id, delivery));
                        let changed = *r != now;
                        *r = now;
                        changed
                    });
                }
            }
            _ = &mut until_deadline, if startup.is_some() => return (got, TIMED_OUT.into()),
        }
    }
}

/// Aborts a task when dropped: the reports of a stream end with it.
struct AbortOnDrop(tokio::task::JoinHandle<()>);

impl Drop for AbortOnDrop {
    fn drop(&mut self) {
        self.0.abort();
    }
}

/// How long a report may take.
pub const REPORT_TIMEOUT: Duration = Duration::from_secs(5);

/// How long a plans stream serves a snapshot whose lease it could not take
/// before it asks for a new one on a new Watch.
#[cfg(not(test))]
const MISSED_GRANT_RETRY: Duration = Duration::from_secs(30);
#[cfg(test)]
const MISSED_GRANT_RETRY: Duration = Duration::from_millis(500);

/// Tells the control plane what is served, one report at a time, always the
/// latest state: states that changed meanwhile are skipped. A failed report
/// is tried again, later each time; a control plane that predates reports
/// (UNIMPLEMENTED) is told nothing more.
async fn report_loop(
    mut client: ConfigDiscoveryClient<Channel>,
    mut latest: tokio::sync::watch::Receiver<Option<Report>>,
    timeout: Duration,
) {
    let mut told: Option<Report> = None;
    let mut backoff = Duration::from_secs(1);
    loop {
        let now = latest.borrow_and_update().clone();
        let Some(now) = now.filter(|n| told.as_ref() != Some(n)) else {
            if latest.changed().await.is_err() {
                return;
            }
            continue;
        };
        let (refused, error) = now.refused.clone().unwrap_or_default();
        let req = pb::ApplyReport {
            serving: now.serving,
            refused,
            error,
            errors: now.errors.clone(),
            geoip: now.geoip.as_ref().map(|g| pb::GeoipDatabase {
                database_type: g.database_type.clone(),
                build_epoch: g.build_epoch,
                sha256: g.sha256.clone(),
            }),
            stream: now.stream.clone(),
            confirmed_access_generation: now.generation,
        };
        match tokio::time::timeout(timeout, client.report(req)).await {
            Ok(Ok(_)) => {
                told = Some(now);
                backoff = Duration::from_secs(1);
            }
            Ok(Err(e)) if e.code() == tonic::Code::Unimplemented => return,
            failed => {
                let why = match failed {
                    Ok(Err(e)) => describe(&e),
                    _ => "timed out".into(),
                };
                warn!("telling the control plane what is served: {why}; again in {backoff:?}");
                // A newer state is tried at once, the same one after the wait.
                let _ = tokio::time::timeout(backoff, latest.changed()).await;
                backoff = (backoff * 2).min(Duration::from_secs(30));
            }
        }
    }
}

fn describe(status: &tonic::Status) -> String {
    use std::error::Error;
    let mut text = format!("{:?}: {}", status.code(), status.message());
    // Sources often repeat what their wrapper already said.
    let mut source = status.source();
    while let Some(e) = source {
        let said = e.to_string();
        if !text.contains(&said) {
            text = format!("{text}: {said}");
        }
        source = e.source();
    }
    text
}

async fn follow(
    cp: ControlPlane,
    connector: Arc<SslConnector>,
    mut f: Follower,
    interval: Duration,
    mut startup: Option<Startup>,
) {
    let mut tick = tokio::time::interval(interval);
    tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    let mut backoff = Duration::from_secs(1);
    // Why the previous attempt failed: a timeout alone says little.
    let mut last_why: Option<String> = None;
    loop {
        let (got, mut why) = match cp.channel(connector.clone()) {
            Ok(channel) => watch(channel, cp.report_timeout, &mut f, &mut tick, &mut startup).await,
            Err(e) => (false, e),
        };
        if got {
            backoff = Duration::from_secs(1);
        }
        if why == TIMED_OUT {
            if let Some(last) = last_why.take() {
                why = format!("{last}, then {TIMED_OUT}");
            }
        }
        last_why = Some(why.clone());
        if let Some(s) = startup.take() {
            if Instant::now() < s.deadline {
                startup = Some(s);
            } else {
                let fallback = match cp.cache_start {
                    CacheStart::Refuse => Err(f.refuse_cache(&cp.endpoint, &why).await),
                    CacheStart::Serve => match f.load_cache().await {
                        Ok(true) => {
                            warn!(
                            "control plane {} unreachable ({why}): serving the cached revision {}",
                            cp.endpoint, f.known
                        );
                            Ok(())
                        }
                        Ok(false) => Err(format!(
                            "control plane {} unreachable and no cache: {why}",
                            cp.endpoint
                        )),
                        Err(e) => Err(format!(
                            "control plane {} unreachable ({why}), and the cache failed: {e}",
                            cp.endpoint
                        )),
                    },
                };
                let failed = fallback.is_err();
                let _ = s.ready.send(fallback);
                if failed {
                    return;
                }
            }
        }
        warn!(
            "control plane {}: {why}; reconnecting in {backoff:?}",
            cp.endpoint
        );
        let mut wait = backoff;
        if let Some(s) = &startup {
            wait = wait.min(s.deadline.saturating_duration_since(Instant::now()));
        }
        tokio::time::sleep(wait).await;
        backoff = (backoff * 2).min(MAX_BACKOFF);
    }
}

/// Where the GeoIP database from the control plane is kept: beside the
/// config cache (`cache.json`: `cache.geoip.mmdb`).
pub fn geoip_cache(cache: &std::path::Path) -> PathBuf {
    cache.with_extension("geoip.mmdb")
}

/// Takes a GeoIP database received and checked, with its file.
type GeoipSink = Arc<dyn Fn(crate::geoip::Database, Vec<u8>) + Send + Sync>;

/// How a WatchGeoip stream ended.
#[derive(Debug, PartialEq)]
enum GeoipEnd {
    /// The control plane streams no database: nothing more to ask.
    Unimplemented,
    /// Ended, why, and whether a database came on it.
    Ended { got: bool, why: String },
}

/// The databases on one WatchGeoip stream, until it ends.
async fn geoip_stream(channel: Channel, known: String, sink: &GeoipSink) -> GeoipEnd {
    let mut client = ConfigDiscoveryClient::new(channel).max_decoding_message_size(MAX_SNAPSHOT);
    let mut got = false;
    let end = |got: bool, why: String| GeoipEnd::Ended { got, why };
    let mut stream = match client
        .watch_geoip(pb::GeoipRequest {
            known_sha256: known,
        })
        .await
    {
        Ok(r) => r.into_inner(),
        Err(e) if e.code() == tonic::Code::Unimplemented => return GeoipEnd::Unimplemented,
        Err(e) => return end(false, describe(&e)),
    };
    // The database coming: its SHA-256, size, and the data so far.
    let mut pending: Option<(String, u64, Vec<u8>)> = None;
    loop {
        let chunk = match stream.message().await {
            Ok(Some(c)) => c,
            Ok(None) => return end(got, "the control plane ended the stream".into()),
            Err(e) if e.code() == tonic::Code::Unimplemented => return GeoipEnd::Unimplemented,
            Err(e) => return end(got, describe(&e)),
        };
        if !chunk.sha256.is_empty() {
            if chunk.size > MAX_GEOIP {
                return end(got, format!("a GeoIP database of {} bytes", chunk.size));
            }
            pending = Some((
                chunk.sha256,
                chunk.size,
                Vec::with_capacity(chunk.size as usize),
            ));
        }
        let Some((_, size, data)) = pending.as_mut() else {
            return end(got, "GeoIP data without its header".into());
        };
        data.extend_from_slice(&chunk.data);
        if data.len() as u64 > *size {
            return end(got, "more GeoIP data than announced".into());
        }
        if !chunk.last {
            continue;
        }
        let (sha, size, data) = pending.take().expect("pending");
        let sink = sink.clone();
        // hashing and opening tens of MiB: off the runtime
        let opened = tokio::task::spawn_blocking(move || {
            if data.len() as u64 != size {
                return Err(format!("{} bytes of GeoIP data, not {size}", data.len()));
            }
            let db = crate::geoip::Database::from_bytes(data.clone())
                .map_err(|e| format!("the GeoIP database does not open: {e}"))?;
            if db.sha256() != sha {
                return Err(format!(
                    "the GeoIP database is not the one announced ({sha})"
                ));
            }
            sink(db, data);
            Ok(())
        })
        .await
        .unwrap_or_else(|e| Err(e.to_string()));
        let outcome = if opened.is_ok() { "ok" } else { "failed" };
        metrics().geoip_reloads.with_label_values(&[outcome]).inc();
        match opened {
            Ok(()) => got = true,
            // the stream is dropped: the next one starts from the database in use
            Err(e) => return end(got, e),
        }
    }
}

/// Follows the GeoIP database of the control plane: `known` is the SHA-256
/// of the one in use. Returns when the control plane streams none.
async fn geoip_follow(
    cp: ControlPlane,
    connector: Arc<SslConnector>,
    known: impl Fn() -> String,
    sink: GeoipSink,
) {
    let mut backoff = Duration::from_secs(1);
    loop {
        let why = match cp.channel(connector.clone()) {
            Ok(channel) => match geoip_stream(channel, known(), &sink).await {
                GeoipEnd::Unimplemented => {
                    info!("control plane {} streams no GeoIP database", cp.endpoint);
                    return;
                }
                GeoipEnd::Ended { got, why } => {
                    if got {
                        backoff = Duration::from_secs(1);
                    }
                    why
                }
            },
            Err(e) => e,
        };
        warn!(
            "GeoIP database from control plane {}: {why}; again in {backoff:?}",
            cp.endpoint
        );
        tokio::time::sleep(backoff).await;
        backoff = (backoff * 2).min(MAX_BACKOFF);
    }
}

/// Writes `data` to `path` atomically: a crash never leaves half a file.
fn write_file_atomically(path: &std::path::Path, data: &[u8]) -> std::io::Result<()> {
    use std::io::Write;
    let tmp = path.with_extension("mmdb.tmp");
    let mut f = std::fs::File::create(&tmp)?;
    f.write_all(data)?;
    f.sync_all()?;
    std::fs::rename(&tmp, path)
}

/// Installs each database from the control plane and keeps it at `cache`.
fn geoip_installer(cache: Option<PathBuf>) -> GeoipSink {
    Arc::new(move |db, data| {
        info!(
            "geoip: database from the control plane ({}, sha256 {})",
            db.kind(),
            db.sha256()
        );
        crate::geoip::install(db);
        if let Some(path) = &cache {
            if let Err(e) = write_file_atomically(path, &data) {
                warn!("geoip: keeping the database at {}: {e}", path.display());
            }
        }
    })
}

/// The GeoIP database kept from the control plane, installed at startup.
fn install_geoip_cache(path: &std::path::Path) {
    if !path.exists() {
        return;
    }
    match crate::geoip::Database::open(path) {
        Ok(db) => {
            info!(
                "geoip: {} kept from the control plane ({})",
                path.display(),
                db.kind()
            );
            crate::geoip::install(db);
        }
        Err(e) => warn!("geoip: the kept database is unusable, waiting for the control plane: {e}"),
    }
}

/// Health reports carry at most this many checkers, and nodes each.
const MAX_HEALTH: usize = 1000;
/// A health report goes when a node's health changes (looked at this often)
/// and at least this often otherwise.
const HEALTH_POLL: Duration = Duration::from_secs(1);
const HEALTH_EVERY: Duration = Duration::from_secs(30);

/// The health of the checked nodes, as the control plane takes it.
fn health_report(states: Vec<crate::health::CheckerState>) -> pb::HealthReport {
    pb::HealthReport {
        checkers: states
            .into_iter()
            .take(MAX_HEALTH)
            .map(|c| pb::HealthChecker {
                owner: c.owner,
                r#type: c.kind.as_str().into(),
                nodes: c
                    .nodes
                    .into_iter()
                    .take(MAX_HEALTH)
                    .map(|n| pb::HealthNode {
                        host: n.host,
                        port: n.port.into(),
                        status: n.health.as_str().into(),
                        success: n.success.into(),
                        http_failure: n.http_failure.into(),
                        tcp_failure: n.tcp_failure.into(),
                        timeout_failure: n.timeout_failure.into(),
                    })
                    .collect(),
            })
            .collect(),
    }
}

/// Tells the control plane the health of the checked nodes: when it
/// changes (looked at every `poll`) and every `every` regardless, so a
/// report that grows old tells the console this data plane stopped. A
/// failed report is tried again, later each time; a control plane without
/// health reports (UNIMPLEMENTED) is told nothing more.
async fn health_follow(
    cp: ControlPlane,
    connector: Arc<SslConnector>,
    poll: Duration,
    every: Duration,
) {
    let mut client: Option<ConfigDiscoveryClient<Channel>> = None;
    let mut sent: Option<(u64, Instant)> = None;
    let mut backoff = Duration::from_secs(1);
    loop {
        let generation = crate::health::generation();
        let due = sent.is_none_or(|(g, at)| g != generation || at.elapsed() >= every);
        if !due {
            tokio::time::sleep(poll).await;
            continue;
        }
        let why = match &mut client {
            Some(c) => {
                let report = health_report(crate::health::states());
                match tokio::time::timeout(cp.report_timeout, c.report_health(report)).await {
                    Ok(Ok(_)) => {
                        sent = Some((generation, Instant::now()));
                        backoff = Duration::from_secs(1);
                        tokio::time::sleep(poll).await;
                        continue;
                    }
                    Ok(Err(e)) if e.code() == tonic::Code::Unimplemented => {
                        info!("control plane {} takes no health reports", cp.endpoint);
                        return;
                    }
                    Ok(Err(e)) => describe(&e),
                    Err(_) => TIMED_OUT.into(),
                }
            }
            None => match cp.channel(connector.clone()) {
                Ok(channel) => {
                    client = Some(ConfigDiscoveryClient::new(channel));
                    continue;
                }
                Err(e) => e,
            },
        };
        warn!("telling the control plane the health of the upstreams: {why}; again in {backoff:?}");
        tokio::time::sleep(backoff).await;
        backoff = (backoff * 2).min(MAX_BACKOFF);
    }
}

pub(crate) fn start(
    cp: ControlPlane,
    compose: Compose,
    interval: Duration,
) -> Result<Store, String> {
    let connector = Arc::new(cp.connector()?);
    let store: Store = Arc::new(ArcSwap::from_pointee(compile(&Snapshot::default(), 0)));
    let follower = Follower {
        compose,
        store: store.clone(),
        cache: cp.cache.clone(),
        known: 0,
        environment: String::new(),
        received: None,
        received_is_latest: false,
        served: None,
        revision: 0,
        serving: 0,
        refused: None,
        errors: Vec::new(),
        skipped: Vec::new(),
        geoip_built: false,
        plans: cp.plans,
        generation: 0,
        lease: None,
        cache_node: cache_node(&cp),
        cache_binding: None,
        lease_environment: None,
        served_generation: 0,
        refuse_start: cp.cache_start == CacheStart::Refuse,
        unsafe_cache: None,
        missed_grant: false,
    };
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .map_err(|e| e.to_string())?;
    let (ready, started) = std::sync::mpsc::sync_channel(1);
    std::thread::Builder::new()
        .name("control-plane".into())
        .spawn(move || {
            // A file watcher test replaces the process-wide GeoIP database.
            // Keep an unrelated test follower's database stable. The override
            // is thread-local and this follower uses a current-thread runtime.
            #[cfg(test)]
            if !cp.geoip {
                crate::geoip::use_none();
            }
            let startup = Startup {
                ready,
                deadline: Instant::now() + cp.startup_timeout,
            };
            rt.block_on(async move {
                if cp.geoip {
                    let cache = cp.cache.as_deref().map(geoip_cache);
                    if let Some(path) = &cache {
                        install_geoip_cache(path);
                    }
                    let known = || crate::geoip::in_use().map(|g| g.sha256).unwrap_or_default();
                    tokio::spawn(geoip_follow(
                        cp.clone(),
                        connector.clone(),
                        known,
                        geoip_installer(cache),
                    ));
                }
                tokio::spawn(health_follow(
                    cp.clone(),
                    connector.clone(),
                    HEALTH_POLL,
                    HEALTH_EVERY,
                ));
                follow(cp, connector, follower, interval, Some(startup)).await
            });
        })
        .map_err(|e| e.to_string())?;
    started
        .recv()
        .map_err(|_| "the control plane client stopped".to_string())??;
    Ok(store)
}

#[cfg(test)]
mod tests {

    #[tokio::test]
    async fn the_cache_never_holds_secret_manager_credentials() {
        let dir = std::env::temp_dir().join(format!("fogw-cache-creds-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("cache.json");
        let snapshot = serde_json::json!({
            "routes": [],
            "secrets": [
                {"id": "vault/1", "uri": "https://v", "prefix": "kv", "token": "hvs.PLAIN"},
                {"id": "aws/1", "region": "r", "access_key_id": "AK",
                 "secret_access_key": "SK.PLAIN", "session_token": "ST.PLAIN"},
                {"id": "gcp/1", "auth_config": {"client_email": "e", "private_key": "PK.PLAIN", "project_id": "p"}},
                {"id": "vault/env", "uri": "https://v", "prefix": "kv", "token": "$env://VAULT_TOKEN"},
                {"id": "aws/wi", "region": "r", "auth_method": "workload_identity"}
            ]
        })
        .to_string();
        write_cache(&path, 3, "default", &snapshot, 0, None)
            .await
            .unwrap();
        let text = std::fs::read_to_string(&path).unwrap();
        for secret in ["hvs.PLAIN", "SK.PLAIN", "ST.PLAIN", "PK.PLAIN"] {
            assert!(
                !text.contains(secret),
                "{secret} written to the cache: {text}"
            );
        }
        let cached: Cached = serde_json::from_str(&text).unwrap();
        let config: serde_json::Value = serde_json::from_str(cached.config.get()).unwrap();
        let managers = config["secrets"].as_array().unwrap();
        assert_eq!(managers[0]["uri"], "https://v");
        assert_eq!(managers[1]["access_key_id"], "AK");
        assert_eq!(managers[2]["auth_config"]["client_email"], "e");
        // a reference is no secret: it stays, and works from the cache
        assert_eq!(managers[3]["token"], "$env://VAULT_TOKEN");
        // nor is a workload identity: that manager works from the cache too
        assert_eq!(managers[4]["auth_method"], "workload_identity");
        assert_eq!(
            cached.unavailable_managers,
            BTreeSet::from(["vault/1".into(), "aws/1".into(), "gcp/1".into()])
        );
        std::fs::remove_dir_all(&dir).unwrap();
    }

    #[tokio::test]
    async fn the_cache_is_readable_by_its_owner_only() {
        use std::os::unix::fs::PermissionsExt;
        let dir = std::env::temp_dir().join(format!("fogw-cache-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("config.json");
        write_cache(&path, 3, "default", r#"{"ssls":[]}"#, 0, None)
            .await
            .unwrap();
        let mode = std::fs::metadata(&path).unwrap().permissions().mode();
        assert_eq!(mode & 0o777, 0o600);
        // and it is rewritten so on the next snapshot
        write_cache(&path, 4, "default", "{}", 0, None)
            .await
            .unwrap();
        assert_eq!(
            std::fs::metadata(&path).unwrap().permissions().mode() & 0o777,
            0o600
        );
        std::fs::remove_dir_all(&dir).unwrap();
    }
    use super::pb::config_discovery_server::{ConfigDiscovery, ConfigDiscoveryServer};
    use super::pb::{
        ApplyAck, ApplyReport, ConfigSnapshot, GeoipChunk, GeoipRequest, HealthReport, WatchRequest,
    };
    use super::*;
    use crate::provider::{self, Source};
    use openssl::asn1::Asn1Time;
    use openssl::bn::{BigNum, MsbOption};
    use openssl::ec::{EcGroup, EcKey};
    use openssl::hash::MessageDigest;
    use openssl::nid::Nid;
    use openssl::pkey::{PKey, Private};
    use openssl::ssl::{
        select_next_proto, AlpnError, SslAcceptor, SslFiletype, SslMethod, SslVerifyMode,
    };
    use openssl::x509::extension::{
        BasicConstraints, ExtendedKeyUsage, KeyUsage, SubjectAlternativeName,
    };
    use openssl::x509::{X509NameBuilder, X509};
    use std::path::Path;
    use std::pin::Pin;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::sync::{Arc, Mutex};
    use std::task::{Context, Poll};
    use std::time::Instant;
    use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
    use tokio::net::{TcpListener, TcpStream};
    use tokio::sync::mpsc;
    use tokio_stream::wrappers::{ReceiverStream, UnboundedReceiverStream};
    use tonic::transport::server::Connected;
    use tonic::{Request, Response, Status};

    // --- a test PKI ------------------------------------------------------

    struct Ca {
        cert: X509,
        key: PKey<Private>,
    }

    fn p256() -> PKey<Private> {
        let group = EcGroup::from_curve_name(Nid::X9_62_PRIME256V1).unwrap();
        PKey::from_ec_key(EcKey::generate(&group).unwrap()).unwrap()
    }

    fn name(cn: &str) -> openssl::x509::X509Name {
        let mut n = X509NameBuilder::new().unwrap();
        n.append_entry_by_text("CN", cn).unwrap();
        n.build()
    }

    fn serial() -> openssl::asn1::Asn1Integer {
        let mut bn = BigNum::new().unwrap();
        bn.rand(127, MsbOption::MAYBE_ZERO, false).unwrap();
        bn.to_asn1_integer().unwrap()
    }

    impl Ca {
        fn new(cn: &str) -> Ca {
            let key = p256();
            let mut b = X509::builder().unwrap();
            b.set_version(2).unwrap();
            b.set_serial_number(&serial()).unwrap();
            b.set_subject_name(&name(cn)).unwrap();
            b.set_issuer_name(&name(cn)).unwrap();
            b.set_pubkey(&key).unwrap();
            b.set_not_before(&Asn1Time::days_from_now(0).unwrap())
                .unwrap();
            b.set_not_after(&Asn1Time::days_from_now(1).unwrap())
                .unwrap();
            b.append_extension(BasicConstraints::new().critical().ca().build().unwrap())
                .unwrap();
            b.append_extension(KeyUsage::new().critical().key_cert_sign().build().unwrap())
                .unwrap();
            b.sign(&key, MessageDigest::sha256()).unwrap();
            Ca {
                cert: b.build(),
                key,
            }
        }

        /// A leaf for `cn`: a server certificate for 127.0.0.1, or a client one.
        fn issue(&self, cn: &str, server: bool) -> (Vec<u8>, Vec<u8>) {
            let key = p256();
            let mut b = X509::builder().unwrap();
            b.set_version(2).unwrap();
            b.set_serial_number(&serial()).unwrap();
            b.set_subject_name(&name(cn)).unwrap();
            b.set_issuer_name(self.cert.subject_name()).unwrap();
            b.set_pubkey(&key).unwrap();
            b.set_not_before(&Asn1Time::days_from_now(0).unwrap())
                .unwrap();
            b.set_not_after(&Asn1Time::days_from_now(1).unwrap())
                .unwrap();
            let mut eku = ExtendedKeyUsage::new();
            if server {
                eku.server_auth();
                let san = SubjectAlternativeName::new()
                    .ip("127.0.0.1")
                    .build(&b.x509v3_context(Some(&self.cert), None))
                    .unwrap();
                b.append_extension(san).unwrap();
            } else {
                eku.client_auth();
            }
            b.append_extension(eku.build().unwrap()).unwrap();
            b.sign(&self.key, MessageDigest::sha256()).unwrap();
            (
                b.build().to_pem().unwrap(),
                key.private_key_to_pem_pkcs8().unwrap(),
            )
        }
    }

    struct Pki {
        dir: tempfile::TempDir,
    }

    impl Pki {
        /// The control plane's CA, its server certificate (signed by
        /// `server_ca`, the same CA unless given) and data plane edge-1's.
        fn new(server_ca: Option<&Ca>) -> Pki {
            let dir = scratch_dir();
            let ca = Ca::new("control plane CA");
            let (crt, key) = server_ca.unwrap_or(&ca).issue("control plane", true);
            std::fs::write(dir.path().join("server.crt"), crt).unwrap();
            std::fs::write(dir.path().join("server.key"), key).unwrap();
            let (crt, key) = ca.issue("edge-1", false);
            std::fs::write(dir.path().join("edge-1.crt"), crt).unwrap();
            std::fs::write(dir.path().join("edge-1.key"), key).unwrap();
            std::fs::write(dir.path().join("ca.crt"), ca.cert.to_pem().unwrap()).unwrap();
            Pki { dir }
        }

        fn path(&self, f: &str) -> PathBuf {
            self.dir.path().join(f)
        }

        fn data_plane(&self, endpoint: &str, timeout: Duration) -> ControlPlane {
            ControlPlane {
                endpoint: endpoint.into(),
                server_name: None,
                ca: self.path("ca.crt"),
                cert: self.path("edge-1.crt"),
                key: self.path("edge-1.key"),
                groups: crate::tls::DEFAULT_GROUPS.into(),
                cache: Some(self.path("cache.json")),
                startup_timeout: timeout,
                report_timeout: REPORT_TIMEOUT,
                geoip: false,
                cache_start: CacheStart::Serve,
                plans: false,
            }
        }
    }

    /// The files of a test: on tmpfs where there is one. The follower
    /// syncs its cache to disk before it serves a revision; on a disk busy
    /// writing (a build just ended) one sync took 8 to 21 s, past the
    /// deadlines of these tests.
    fn scratch_dir() -> tempfile::TempDir {
        tempfile::tempdir_in("/dev/shm")
            .or_else(|_| tempfile::tempdir())
            .unwrap()
    }

    // --- a fake control plane over OpenSSL mutual TLS ----------------------

    #[derive(Clone)]
    struct ClientCn(String);

    struct Tls(tokio_openssl::SslStream<TcpStream>, String);

    impl Connected for Tls {
        type ConnectInfo = ClientCn;
        fn connect_info(&self) -> ClientCn {
            ClientCn(self.1.clone())
        }
    }

    impl AsyncRead for Tls {
        fn poll_read(
            self: Pin<&mut Self>,
            cx: &mut Context<'_>,
            buf: &mut ReadBuf<'_>,
        ) -> Poll<std::io::Result<()>> {
            Pin::new(&mut self.get_mut().0).poll_read(cx, buf)
        }
    }

    impl AsyncWrite for Tls {
        fn poll_write(
            self: Pin<&mut Self>,
            cx: &mut Context<'_>,
            buf: &[u8],
        ) -> Poll<std::io::Result<usize>> {
            Pin::new(&mut self.get_mut().0).poll_write(cx, buf)
        }
        fn poll_flush(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
            Pin::new(&mut self.get_mut().0).poll_flush(cx)
        }
        fn poll_shutdown(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
            Pin::new(&mut self.get_mut().0).poll_shutdown(cx)
        }
    }

    /// One Watch call: what the data plane said and who it is, and where to
    /// push further snapshots (dropping it ends the stream).
    struct Call {
        req: WatchRequest,
        cn: String,
        tls13_group: String,
        /// The stream id this call's snapshots carry (empty: a control
        /// plane from before stream ids).
        stream: String,
        tx: mpsc::Sender<Result<ConfigSnapshot, Status>>,
    }

    #[derive(Clone)]
    struct Fake {
        current: Arc<Mutex<Option<ConfigSnapshot>>>,
        calls: mpsc::UnboundedSender<Call>,
        reports: mpsc::UnboundedSender<ApplyReport>,
        /// A control plane from before reports: Report is unimplemented.
        no_reports: bool,
        /// A report of this revision is answered only once `release` is
        /// notified: a slow control plane.
        hold: Arc<Mutex<Option<u64>>>,
        release: Arc<tokio::sync::Notify>,
        /// Whether the held report is still waiting for `release`: it
        /// stops when released, or when the data plane gives it up.
        held: Arc<AtomicBool>,
        geoip: GeoipFake,
        health: HealthFake,
        /// Whether each Watch call gets a stream id of its own, and how
        /// many calls came.
        stamp: Arc<AtomicBool>,
        watches: Arc<std::sync::atomic::AtomicU64>,
    }

    /// Clears `held` when the held report ends, however it ends.
    struct Held(Arc<AtomicBool>);

    impl Drop for Held {
        fn drop(&mut self) {
            self.0.store(false, Ordering::SeqCst);
        }
    }

    /// What ReportHealth got, and whether it is unimplemented.
    #[derive(Clone, Default)]
    struct HealthFake {
        reports: Arc<Mutex<Vec<HealthReport>>>,
        unimplemented: Arc<std::sync::atomic::AtomicBool>,
    }

    type GeoipTx = mpsc::Sender<Result<GeoipChunk, Status>>;

    /// What WatchGeoip answers: these chunks on each stream (None:
    /// unimplemented), and the SHA-256 each stream was opened with.
    #[derive(Clone, Default)]
    struct GeoipFake {
        chunks: Arc<Mutex<Option<Vec<GeoipChunk>>>>,
        known: Arc<Mutex<Vec<String>>>,
        // the open streams, kept open
        open: Arc<Mutex<Vec<GeoipTx>>>,
    }

    #[tonic::async_trait]
    impl ConfigDiscovery for Fake {
        type WatchStream = ReceiverStream<Result<ConfigSnapshot, Status>>;
        type WatchGeoipStream = ReceiverStream<Result<GeoipChunk, Status>>;

        async fn watch_geoip(
            &self,
            req: Request<GeoipRequest>,
        ) -> Result<Response<Self::WatchGeoipStream>, Status> {
            let Some(chunks) = self.geoip.chunks.lock().unwrap().clone() else {
                return Err(Status::unimplemented("WatchGeoip"));
            };
            self.geoip
                .known
                .lock()
                .unwrap()
                .push(req.into_inner().known_sha256);
            let (tx, rx) = mpsc::channel(chunks.len().max(1));
            for c in chunks {
                tx.send(Ok(c)).await.unwrap();
            }
            self.geoip.open.lock().unwrap().push(tx);
            Ok(Response::new(ReceiverStream::new(rx)))
        }

        async fn watch(
            &self,
            req: Request<WatchRequest>,
        ) -> Result<Response<Self::WatchStream>, Status> {
            let info = req
                .extensions()
                .get::<ClientCn>()
                .cloned()
                .expect("connect info");
            let (cn, group) = info.0.split_once('|').unwrap();
            let (tx, rx) = mpsc::channel(8);
            let n = self.watches.fetch_add(1, Ordering::SeqCst) + 1;
            let stream = if self.stamp.load(Ordering::SeqCst) {
                format!("stream-{n}")
            } else {
                String::new()
            };
            let current = self.current.lock().unwrap().clone();
            if let Some(mut snap) = current {
                snap.stream = stream.clone();
                tx.send(Ok(snap)).await.unwrap();
            }
            let _ = self.calls.send(Call {
                req: req.into_inner(),
                cn: cn.into(),
                tls13_group: group.into(),
                stream,
                tx,
            });
            Ok(Response::new(ReceiverStream::new(rx)))
        }

        async fn report_health(
            &self,
            req: Request<HealthReport>,
        ) -> Result<Response<ApplyAck>, Status> {
            if self
                .health
                .unimplemented
                .load(std::sync::atomic::Ordering::Relaxed)
            {
                return Err(Status::unimplemented("ReportHealth"));
            }
            self.health.reports.lock().unwrap().push(req.into_inner());
            Ok(Response::new(ApplyAck {}))
        }

        async fn report(&self, req: Request<ApplyReport>) -> Result<Response<ApplyAck>, Status> {
            if self.no_reports {
                return Err(Status::unimplemented("Report"));
            }
            let serving = req.get_ref().serving;
            // Held and waiting before the test sees the report: it may
            // check `held` or release it at once.
            let held = (*self.hold.lock().unwrap() == Some(serving)).then(|| {
                self.held.store(true, Ordering::SeqCst);
                (Held(self.held.clone()), self.release.notified())
            });
            let _ = self.reports.send(req.into_inner());
            if let Some((_held, released)) = held {
                released.await;
            }
            Ok(Response::new(ApplyAck {}))
        }
    }

    struct Server {
        rt: tokio::runtime::Runtime,
        addr: String,
        current: Arc<Mutex<Option<ConfigSnapshot>>>,
        calls: mpsc::UnboundedReceiver<Call>,
        reports: mpsc::UnboundedReceiver<ApplyReport>,
        hold: Arc<Mutex<Option<u64>>>,
        release: Arc<tokio::sync::Notify>,
        held: Arc<AtomicBool>,
        geoip: GeoipFake,
        health: HealthFake,
        stamp: Arc<AtomicBool>,
    }

    impl Server {
        fn start(pki: &Pki, first: Option<ConfigSnapshot>) -> Server {
            Server::start_with(pki, first, false)
        }

        fn start_with(pki: &Pki, first: Option<ConfigSnapshot>, no_reports: bool) -> Server {
            let rt = tokio::runtime::Builder::new_multi_thread()
                .worker_threads(2)
                .enable_all()
                .build()
                .unwrap();
            let mut acc = SslAcceptor::mozilla_modern_v5(SslMethod::tls_server()).unwrap();
            acc.set_certificate_chain_file(pki.path("server.crt"))
                .unwrap();
            acc.set_private_key_file(pki.path("server.key"), SslFiletype::PEM)
                .unwrap();
            acc.set_ca_file(pki.path("ca.crt")).unwrap();
            acc.set_verify(SslVerifyMode::PEER | SslVerifyMode::FAIL_IF_NO_PEER_CERT);
            acc.set_alpn_select_callback(|_, client| {
                select_next_proto(b"\x02h2", client).ok_or(AlpnError::NOACK)
            });
            let acc = Arc::new(acc.build());
            let listener = rt.block_on(TcpListener::bind("127.0.0.1:0")).unwrap();
            let addr = listener.local_addr().unwrap().to_string();
            let (conns_tx, conns_rx) = mpsc::unbounded_channel::<std::io::Result<Tls>>();
            rt.spawn(async move {
                loop {
                    let Ok((tcp, _)) = listener.accept().await else {
                        return;
                    };
                    let acc = acc.clone();
                    let conns_tx = conns_tx.clone();
                    tokio::spawn(async move {
                        let ssl = openssl::ssl::Ssl::new(acc.context()).unwrap();
                        let mut s = tokio_openssl::SslStream::new(ssl, tcp).unwrap();
                        if Pin::new(&mut s).accept().await.is_err() {
                            return; // e.g. no or untrusted client certificate
                        }
                        let cn = s
                            .ssl()
                            .peer_certificate()
                            .and_then(|c| {
                                c.subject_name()
                                    .entries_by_nid(Nid::COMMONNAME)
                                    .next()
                                    .map(|e| {
                                        String::from_utf8_lossy(e.data().as_slice()).into_owned()
                                    })
                            })
                            .unwrap_or_default();
                        let info = format!(
                            "{cn}|{}",
                            s.ssl().version_str().to_owned()
                                + " "
                                + &crate::tls::negotiated_group(s.ssl()).unwrap_or_default()
                        );
                        let _ = conns_tx.send(Ok(Tls(s, info)));
                    });
                }
            });
            let current = Arc::new(Mutex::new(first));
            let (calls_tx, calls) = mpsc::unbounded_channel();
            let (reports_tx, reports) = mpsc::unbounded_channel();
            let hold = Arc::new(Mutex::new(None));
            let release = Arc::new(tokio::sync::Notify::new());
            let held = Arc::new(AtomicBool::new(false));
            let geoip = GeoipFake::default();
            let health = HealthFake::default();
            let stamp = Arc::new(AtomicBool::new(true));
            let fake = Fake {
                current: current.clone(),
                calls: calls_tx,
                reports: reports_tx,
                no_reports,
                hold: hold.clone(),
                release: release.clone(),
                held: held.clone(),
                geoip: geoip.clone(),
                health: health.clone(),
                stamp: stamp.clone(),
                watches: Default::default(),
            };
            rt.spawn(
                tonic::transport::Server::builder()
                    .add_service(ConfigDiscoveryServer::new(fake))
                    .serve_with_incoming(UnboundedReceiverStream::new(conns_rx)),
            );
            Server {
                rt,
                addr,
                current,
                calls,
                reports,
                hold,
                release,
                held,
                geoip,
                health,
                stamp,
            }
        }

        /// Whether later Watch calls get a stream id: false plays a
        /// control plane from before stream ids.
        fn stamp_streams(&self, stamp: bool) {
            self.stamp.store(stamp, Ordering::SeqCst);
        }

        /// Whether the held report is still waiting to be released.
        fn held(&self) -> bool {
            self.held.load(Ordering::SeqCst)
        }

        fn next_report(&mut self) -> ApplyReport {
            self.rt
                .block_on(async {
                    tokio::time::timeout(Duration::from_secs(10), self.reports.recv()).await
                })
                .expect("no report")
                .unwrap()
        }

        fn next_call(&mut self) -> Call {
            self.rt
                .block_on(async {
                    tokio::time::timeout(Duration::from_secs(10), self.calls.recv()).await
                })
                .expect("no Watch call")
                .unwrap()
        }

        /// Makes `snap` current and pushes it on `call`'s stream, with
        /// that call's stream id.
        fn push(&self, call: &Call, mut snap: ConfigSnapshot) {
            *self.current.lock().unwrap() = Some(snap.clone());
            snap.stream = call.stream.clone();
            self.rt.block_on(call.tx.send(Ok(snap))).unwrap();
        }
    }

    fn routes(revision: u64, ids: &[&str]) -> ConfigSnapshot {
        let routes: Vec<_> = ids
            .iter()
            .map(|id| {
                serde_json::json!({"id": id, "uri": format!("/{id}"),
                    "upstream": {"type": "roundrobin", "nodes": {"127.0.0.1:1": 1}}})
            })
            .collect();
        ConfigSnapshot {
            revision,
            environment: "prod".into(),
            config: serde_json::to_vec(&serde_json::json!({"routes": routes, "services": [],
                "upstreams": [], "consumers": [], "plugin_configs": [], "global_rules": [],
                "consumer_groups": [], "ssls": [], "plugin_metadata": []}))
            .unwrap(),
            stream: String::new(),
            ..Default::default()
        }
    }

    fn served(store: &Store) -> Vec<String> {
        let mut ids: Vec<_> = store.load().routes.iter().map(|r| r.id.clone()).collect();
        ids.sort();
        ids
    }

    fn eventually(store: &Store, want: &[&str]) {
        let deadline = Instant::now() + Duration::from_secs(10);
        while served(store) != want {
            assert!(
                Instant::now() < deadline,
                "serving {:?}, want {want:?}",
                served(store)
            );
            std::thread::sleep(Duration::from_millis(20));
        }
    }

    fn start_dp(cp: ControlPlane) -> Result<Store, String> {
        provider::start(
            Source::ControlPlane(cp),
            None,
            vec![],
            Duration::from_millis(100),
        )
    }

    /// `data` as WatchGeoip sends it, announced as `sha`, in three chunks.
    fn geoip_chunks(data: &[u8], sha: &str) -> Vec<GeoipChunk> {
        let third = data.len() / 3 + 1;
        let pieces: Vec<_> = data.chunks(third).collect();
        pieces
            .iter()
            .enumerate()
            .map(|(i, p)| GeoipChunk {
                sha256: if i == 0 { sha.into() } else { String::new() },
                edition: if i == 0 {
                    "GeoLite2-City".into()
                } else {
                    String::new()
                },
                size: if i == 0 { data.len() as u64 } else { 0 },
                data: p.to_vec(),
                last: i == pieces.len() - 1,
            })
            .collect()
    }

    /// Follows the server's GeoIP stream for `for_`: the SHA-256 of each
    /// database handed over, and whether the follower returned.
    fn follow_geoip(pki: &Pki, server: &Server, for_: Duration) -> (Vec<String>, bool) {
        let cp = pki.data_plane(&server.addr, Duration::from_secs(5));
        let connector = Arc::new(cp.connector().unwrap());
        let got = Arc::new(Mutex::new(Vec::new()));
        let sink: GeoipSink = {
            let got = got.clone();
            Arc::new(move |db, data| {
                assert_eq!(crate::geoip::hex_sha256(&data), db.sha256());
                got.lock().unwrap().push(db.sha256().to_string());
            })
        };
        let rt = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let returned = rt
            .block_on(async {
                tokio::time::timeout(for_, geoip_follow(cp, connector, String::new, sink)).await
            })
            .is_ok();
        let got = got.lock().unwrap().clone();
        (got, returned)
    }

    /// Runs the health reporter against `server` for `for_` (polling every
    /// 20 ms, a report at least every `every`) while `meanwhile` runs; whether
    /// it returned.
    fn follow_health(
        pki: &Pki,
        server: &Server,
        every: Duration,
        for_: Duration,
        meanwhile: impl FnOnce() + Send + 'static,
    ) -> bool {
        let cp = pki.data_plane(&server.addr, Duration::from_secs(5));
        let connector = Arc::new(cp.connector().unwrap());
        let rt = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let side = std::thread::spawn(meanwhile);
        let returned = rt
            .block_on(async {
                tokio::time::timeout(
                    for_,
                    health_follow(cp, connector, Duration::from_millis(20), every),
                )
                .await
            })
            .is_ok();
        side.join().unwrap();
        returned
    }

    fn node_status(r: &HealthReport, owner: &str, port: u32) -> Option<String> {
        r.checkers
            .iter()
            .find(|c| c.owner == owner)?
            .nodes
            .iter()
            .find(|n| n.port == port)
            .map(|n| n.status.clone())
    }

    #[test]
    fn reports_the_health_of_its_nodes_when_it_changes_and_regularly() {
        let pki = Pki::new(None);
        let server = Server::start(&pki, None);
        let source = serde_json::json!({"active": {"type": "tcp",
            "healthy": {"interval": 3600}, "unhealthy": {"interval": 3600, "tcp_failures": 1}}});
        let c = crate::health::checker(
            "upstreams/cp-health-test",
            &source,
            vec![crate::health::TargetSpec {
                host: "10.9.9.1".into(),
                port: 7001,
                host_header: None,
            }],
        )
        .unwrap();
        let c2 = c.clone();
        let returned = follow_health(
            &pki,
            &server,
            Duration::from_millis(400),
            Duration::from_millis(1500),
            move || {
                std::thread::sleep(Duration::from_millis(300));
                c2.report("10.9.9.1", 7001, crate::health::Outcome::TcpFailure, true);
            },
        );
        assert!(!returned, "it goes on reporting");
        let reports = server.health.reports.lock().unwrap().clone();
        let seen: Vec<Option<String>> = reports
            .iter()
            .map(|r| node_status(r, "upstreams/cp-health-test", 7001))
            .collect();
        assert_eq!(seen.first(), Some(&Some("healthy".into())), "{seen:?}");
        let i = seen
            .iter()
            .position(|s| s.as_deref() == Some("unhealthy"))
            .expect("the change is reported");
        // the change goes out at once, not at the next regular report
        assert!(i <= 2, "{seen:?}");
        // and the same state again, regularly
        assert!(seen.len() > i + 1, "{seen:?}");
        let tcp = &reports[i]
            .checkers
            .iter()
            .find(|c| c.owner == "upstreams/cp-health-test");
        assert_eq!(tcp.map(|c| c.r#type.as_str()), Some("tcp"));
        drop(c);
    }

    #[test]
    fn a_control_plane_without_health_reports_is_told_no_more() {
        let pki = Pki::new(None);
        let server = Server::start(&pki, None);
        server
            .health
            .unimplemented
            .store(true, std::sync::atomic::Ordering::Relaxed);
        let returned = follow_health(
            &pki,
            &server,
            Duration::from_millis(100),
            Duration::from_secs(5),
            || {},
        );
        assert!(returned);
    }

    #[test]
    fn health_reports_are_capped() {
        let states = (0..MAX_HEALTH + 5)
            .map(|i| crate::health::CheckerState {
                owner: format!("upstreams/{i}"),
                kind: crate::health::Kind::Http,
                nodes: Vec::new(),
            })
            .collect();
        assert_eq!(health_report(states).checkers.len(), MAX_HEALTH);
    }

    #[test]
    fn the_geoip_database_of_the_control_plane_is_checked_then_installed() {
        let pki = Pki::new(None);
        let server = Server::start(&pki, None);
        let db = crate::geoip::testdb::sample();
        let sha = crate::geoip::hex_sha256(&db);
        *server.geoip.chunks.lock().unwrap() = Some(geoip_chunks(&db, &sha));
        let (got, returned) = follow_geoip(&pki, &server, Duration::from_secs(2));
        assert_eq!(got, vec![sha]);
        assert!(!returned, "the stream stays open for the next database");
        assert_eq!(*server.geoip.known.lock().unwrap(), vec![String::new()]);
    }

    #[test]
    fn a_geoip_database_that_is_not_the_one_announced_is_refused() {
        let pki = Pki::new(None);
        let server = Server::start(&pki, None);
        let db = crate::geoip::testdb::sample();
        let wrong = "0".repeat(64);
        *server.geoip.chunks.lock().unwrap() = Some(geoip_chunks(&db, &wrong));
        let (got, _) = follow_geoip(&pki, &server, Duration::from_millis(2500));
        assert!(got.is_empty(), "installed {got:?}");
        // refused, then asked again after a while
        assert!(server.geoip.known.lock().unwrap().len() >= 2);
        // so is what does not open as a database
        let junk = b"not a database".to_vec();
        *server.geoip.chunks.lock().unwrap() =
            Some(geoip_chunks(&junk, &crate::geoip::hex_sha256(&junk)));
        let (got, _) = follow_geoip(&pki, &server, Duration::from_millis(500));
        assert!(got.is_empty(), "installed {got:?}");
    }

    #[test]
    fn a_control_plane_without_geoip_is_asked_no_more() {
        let pki = Pki::new(None);
        let server = Server::start(&pki, None);
        let (got, returned) = follow_geoip(&pki, &server, Duration::from_secs(5));
        assert!(got.is_empty() && returned);
    }

    #[test]
    fn geoip_restriction_is_built_once_the_first_database_comes() {
        let rt = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let store: Store = Arc::new(ArcSwap::from_pointee(compile(&Snapshot::default(), 0)));
        let mut f = Follower {
            compose: Compose {
                cert_dir: None,
                skip_plugins: Vec::new(),
                secrets: crate::secrets::Resolver::default(),
            },
            store: store.clone(),
            cache: None,
            known: 0,
            environment: String::new(),
            received: None,
            received_is_latest: false,
            served: None,
            revision: 0,
            serving: 0,
            refused: None,
            errors: Vec::new(),
            skipped: Vec::new(),
            geoip_built: false,
            plans: false,
            generation: 0,
            lease: None,
            cache_node: None,
            cache_binding: None,
            lease_environment: None,
            served_generation: 0,
            refuse_start: false,
            unsafe_cache: None,
            missed_grant: false,
        };
        let config = serde_json::json!({"routes": [{"id": "r", "uri": "/",
            "plugins": {"geoip-restriction": {"allow": [{"country": "BR"}]}},
            "upstream": {"type": "roundrobin", "nodes": {"127.0.0.1:1": 1}}}]});
        crate::geoip::use_none();
        rt.block_on(f.accept(
            1,
            "prod",
            config.to_string().as_bytes(),
            Some(&BTreeSet::new()),
            0,
            None,
        ))
        .unwrap();
        assert!(
            !store.load().warnings.is_empty(),
            "built without a database"
        );
        crate::geoip::use_sample();
        rt.block_on(f.refresh()).unwrap();
        assert!(
            store.load().warnings.is_empty(),
            "{:?}",
            store.load().warnings
        );
    }

    fn closed_port() -> String {
        let l = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        l.local_addr().unwrap().to_string()
    }

    #[test]
    fn reports_the_revision_it_serves() {
        let pki = Pki::new(None);
        let mut cp = Server::start(&pki, Some(routes(7, &["a"])));
        let _store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        let call = cp.next_call();
        let r = cp.next_report();
        assert_eq!((r.serving, r.refused, r.error.as_str()), (7, 0, ""));
        cp.push(&call, routes(8, &["a", "b"]));
        let r = cp.next_report();
        assert_eq!((r.serving, r.refused), (8, 0));
    }

    #[test]
    fn reports_a_revision_it_refuses_and_goes_on_serving_the_last() {
        let pki = Pki::new(None);
        let mut cp = Server::start(&pki, Some(routes(7, &["a"])));
        let store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        let call = cp.next_call();
        assert_eq!(cp.next_report().serving, 7);
        let mut bad = routes(8, &["b"]);
        bad.config = b"{not json".to_vec();
        cp.push(&call, bad);
        let r = cp.next_report();
        assert_eq!((r.serving, r.refused), (7, 8));
        assert!(!r.error.is_empty());
        assert_eq!(served(&store), ["a"]);
        // The next good revision clears the refusal.
        cp.push(&call, routes(9, &["c"]));
        let r = cp.next_report();
        assert_eq!((r.serving, r.refused, r.error.as_str()), (9, 0, ""));
    }

    #[test]
    fn reports_what_of_the_revision_it_serves_could_not_be_built() {
        let pki = Pki::new(None);
        let mut cp = Server::start(&pki, Some(routes(7, &["a"])));
        let store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        let call = cp.next_call();
        let r = cp.next_report();
        assert_eq!((r.serving, r.errors.len()), (7, 0));
        // b's plugin cannot be built: the revision is served, b answers 503,
        // and the report says so
        let mut broken = routes(8, &["a", "b"]);
        let mut cfg: serde_json::Value = serde_json::from_slice(&broken.config).unwrap();
        cfg["routes"][1]["plugins"] =
            serde_json::json!({"script": {"source": "function request(r) {}", "timeout_ms": 0}});
        broken.config = serde_json::to_vec(&cfg).unwrap();
        cp.push(&call, broken);
        let r = cp.next_report();
        assert_eq!((r.serving, r.refused), (8, 0));
        assert_eq!(r.errors.len(), 1, "{:?}", r.errors);
        assert!(
            r.errors[0].starts_with("route b: ") && r.errors[0].contains("timeout_ms"),
            "{:?}",
            r.errors
        );
        assert_eq!(served(&store), ["a", "b"]);
        // fixed: nothing more to say
        cp.push(&call, routes(9, &["a", "b"]));
        let r = cp.next_report();
        assert_eq!((r.serving, r.errors.len()), (9, 0));
    }

    // Certificates without a usable key are left out before the snapshot
    // is compared: when only they change, nothing is built again, and the
    // report still follows them.
    #[test]
    fn reports_certificates_left_out_when_nothing_else_changed() {
        let pki = Pki::new(None);
        let mut cp = Server::start(&pki, Some(routes(1, &["a"])));
        let store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        let call = cp.next_call();
        assert!(cp.next_report().errors.is_empty());
        let built = store.load().revision;
        let mut found = Vec::new();
        for (rev, left_out) in [(2, Some("alpha")), (3, Some("beta")), (4, None)] {
            let mut snap = routes(rev, &["a"]);
            let mut value: serde_json::Value = serde_json::from_slice(&snap.config).unwrap();
            if let Some(id) = left_out {
                value["ssls"] = serde_json::json!([{"id": id, "sni": "api.test"}]);
            }
            snap.config = serde_json::to_vec(&value).unwrap();
            cp.push(&call, snap);
            let r = cp.next_report();
            assert_eq!(r.serving, rev);
            found.push(r.errors);
        }
        assert_eq!(store.load().revision, built, "built again");
        assert!(
            found[0].iter().any(|s| s.starts_with("ssl alpha:")),
            "{found:?}"
        );
        assert!(
            found[1].iter().any(|s| s.starts_with("ssl beta:")),
            "{found:?}"
        );
        assert!(
            found[1].iter().all(|s| !s.starts_with("ssl alpha:")),
            "{found:?}"
        );
        assert!(found[2].is_empty(), "{found:?}");
    }

    #[test]
    fn report_errors_are_clipped_on_a_character_boundary() {
        assert_eq!(clip("short", 10), "short");
        let long = "é".repeat(400);
        let c = clip(&long, REPORT_ERROR_LEN);
        assert!(
            c.len() <= REPORT_ERROR_LEN && c.ends_with('…'),
            "{}",
            c.len()
        );
        assert!(c.len() > REPORT_ERROR_LEN - 4);
    }

    // A control plane slow to answer a report does not hold the next
    // revision back: reports go on their own, the latest state first. The
    // report of 7 never times out here, so it ends only when released: the
    // newer revisions are served while it is still pending, however long
    // the host takes to write the cache.
    #[test]
    fn a_slow_report_does_not_hold_the_next_revision() {
        let pki = Pki::new(None);
        let mut cp = Server::start(&pki, None);
        *cp.hold.lock().unwrap() = Some(7);
        *cp.current.lock().unwrap() = Some(routes(7, &["a"]));
        let mut dp = pki.data_plane(&cp.addr, Duration::from_secs(10));
        dp.report_timeout = Duration::from_secs(3600);
        let store = start_dp(dp).unwrap();
        let call = cp.next_call();
        assert_eq!(cp.next_report().serving, 7, "the report of 7 is held");
        cp.push(&call, routes(8, &["b"]));
        eventually(&store, &["b"]);
        assert!(cp.held(), "revision 8 was served after the report of 7");
        let mut bad = routes(9, &["c"]);
        bad.config = b"{not json".to_vec();
        cp.push(&call, bad);
        cp.push(&call, routes(10, &["d"]));
        eventually(&store, &["d"]);
        assert!(cp.held(), "revision 10 was served after the report of 7");
        cp.release.notify_waiters();
        // What it serves now is told last, whatever was skipped meanwhile.
        let deadline = Instant::now() + Duration::from_secs(10);
        loop {
            let r = cp.next_report();
            if (r.serving, r.refused) == (10, 0) {
                break;
            }
            assert!(Instant::now() < deadline, "last report {r:?}");
        }
    }

    #[test]
    fn a_control_plane_without_reports_is_still_followed() {
        let pki = Pki::new(None);
        let mut cp = Server::start_with(&pki, Some(routes(7, &["a"])), true);
        let store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        let call = cp.next_call();
        cp.push(&call, routes(8, &["a", "b"]));
        eventually(&store, &["a", "b"]);
    }

    #[test]
    fn follows_the_control_plane_over_mutual_post_quantum_tls() {
        let pki = Pki::new(None);
        let mut cp = Server::start(&pki, Some(routes(7, &["a"])));
        let store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        assert_eq!(served(&store), ["a"]);

        let call = cp.next_call();
        assert_eq!(call.cn, "edge-1");
        assert_eq!(call.tls13_group, "TLSv1.3 X25519MLKEM768");
        assert_eq!(call.req.version, env!("CARGO_PKG_VERSION"));
        assert_eq!(call.req.known_revision, 0);
        assert_eq!(call.req.stream_ports, "", "no --stream-ports");

        cp.push(&call, routes(8, &["a", "b"]));
        eventually(&store, &["a", "b"]);
    }

    /// An application, a subscription's consumer bound to svc-a, a
    /// consumer bound by hand to svc-b and another application; with
    /// `secrets`, a manager whose token is written inline.
    fn bound_snapshot(revision: u64, secrets: bool) -> ConfigSnapshot {
        let mut snap = routes(revision, &["a"]);
        let mut config: serde_json::Value = serde_json::from_slice(&snap.config).unwrap();
        config["consumers"] = serde_json::json!([
            {"username": "app", "plugins": {"key-auth": {"key": "k-app"}}},
            {"username": "dev-a", "labels": {"_fuseone_service": "svc-a", "_fuseone_subscription": "s1"},
             "plugins": {"key-auth": {"key": "fo_bound_a"}}},
            {"username": "partner", "labels": {"_fuseone_service": "svc-b"},
             "plugins": {"key-auth": {"key": "k-bound-partner"}}},
            {"username": "app2", "labels": {"team": "ops"}, "plugins": {"key-auth": {"key": "k-app2"}}}
        ]);
        if secrets {
            config["secrets"] = serde_json::json!([
                {"id": "vault/1", "uri": "https://v", "prefix": "kv", "token": "hvs.PLAIN"}
            ]);
        }
        snap.config = serde_json::to_vec(&config).unwrap();
        snap
    }

    /// What a data plane of an earlier version reads of a cache file.
    #[derive(Deserialize)]
    struct EarlierCache {
        config: Box<RawValue>,
    }

    fn consumer_names(config: &str) -> Vec<String> {
        Snapshot::from_json(config)
            .unwrap()
            .consumers
            .iter()
            .map(|c| c.username.clone())
            .collect()
    }

    fn served_consumers(store: &Store) -> Vec<String> {
        let mut names: Vec<_> = store.load().consumers.by_name.keys().cloned().collect();
        names.sort();
        names
    }

    /// The bound consumers are not in what an earlier version reads, which
    /// does not enforce the binding; this version gets them back in place.
    fn assert_split(text: &str) {
        let earlier: EarlierCache = serde_json::from_str(text).unwrap();
        assert!(
            !earlier.config.get().contains("_fuseone_")
                && !earlier.config.get().contains("k-bound"),
            "an earlier version reads bound consumers: {}",
            earlier.config.get()
        );
        assert_eq!(consumer_names(earlier.config.get()), ["app", "app2"]);
        let cached: Cached = serde_json::from_str(text).unwrap();
        assert_eq!(cached.bound_consumers.len(), 2);
        assert_eq!(
            consumer_names(&cached.joined().unwrap()),
            ["app", "dev-a", "partner", "app2"]
        );
    }

    fn mode(path: &std::path::Path) -> u32 {
        use std::os::unix::fs::PermissionsExt;
        std::fs::metadata(path).unwrap().permissions().mode() & 0o777
    }

    #[test]
    fn the_watch_request_announces_the_service_binding() {
        let pki = Pki::new(None);
        let mut cp = Server::start(&pki, Some(routes(1, &["a"])));
        let _store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        let call = cp.next_call();
        assert_eq!(call.req.capabilities, ["consumer-service-binding"]);
    }

    #[tokio::test]
    async fn the_cache_keeps_bound_consumers_out_of_what_an_earlier_version_reads() {
        for secrets in [false, true] {
            let pki = Pki::new(None);
            let path = pki.path("cache.json");
            let snap = bound_snapshot(3, secrets);
            write_cache(
                &path,
                3,
                "prod",
                std::str::from_utf8(&snap.config).unwrap(),
                0,
                None,
            )
            .await
            .unwrap();
            let text = std::fs::read_to_string(&path).unwrap();
            assert_split(&text);
            assert!(!text.contains("hvs.PLAIN"), "a manager's token cached");
            let cached: Cached = serde_json::from_str(&text).unwrap();
            assert_eq!(cached.unavailable_managers.len(), usize::from(secrets));
            assert_eq!(mode(&path), 0o600);
        }
    }

    #[test]
    fn recomposing_keeps_the_valid_bindings_in_their_places() {
        let raw = |v: serde_json::Value| RawValue::from_string(v.to_string()).unwrap();
        let cached = Cached {
            revision: 1,
            environment: "prod".into(),
            config: raw(serde_json::json!({"consumers": [
                {"username": "app"}, {"username": "app2"}
            ]})),
            unavailable_managers: BTreeSet::new(),
            plan_state: None,
            bound_consumers: vec![
                BoundConsumer {
                    index: 1,
                    consumer: raw(serde_json::json!(
                    {"username": "dev-a", "labels": {"_fuseone_service": "svc-a"}})),
                },
                BoundConsumer {
                    index: 2,
                    consumer: raw(serde_json::json!(
                    {"username": "empty", "labels": {"_fuseone_service": ""}})),
                },
                BoundConsumer {
                    index: 2,
                    consumer: raw(serde_json::json!(
                    {"username": "orphan", "labels": {"_fuseone_subscription": "s"}})),
                },
                BoundConsumer {
                    index: 3,
                    consumer: raw(serde_json::json!("not a consumer")),
                },
                BoundConsumer {
                    index: 9,
                    consumer: raw(serde_json::json!(
                    {"username": "partner", "labels": {"_fuseone_service": "svc-b"}})),
                },
            ],
            access_generation: 0,
            lease: None,
        };
        assert_eq!(
            consumer_names(&cached.joined().unwrap()),
            ["app", "dev-a", "app2", "partner"]
        );
    }

    #[test]
    fn dropping_an_invalid_binding_preserves_the_relative_order_of_the_rest() {
        let mut cached = Cached {
            revision: 1,
            environment: "prod".into(),
            config: RawValue::from_string(
                serde_json::json!({"consumers": [
                    {"username":"app"},
                    {"username":"orphan","labels":{"_fuseone_subscription":"s"}},
                    {"username":"first","labels":{"_fuseone_service":"svc-a"}},
                    {"username":"second","labels":{"_fuseone_service":"svc-b"}},
                    {"username":"last"}
                ]})
                .to_string(),
            )
            .unwrap(),
            unavailable_managers: BTreeSet::new(),
            bound_consumers: Vec::new(),
            plan_state: None,
            access_generation: 0,
            lease: None,
        };
        let expected = ["app", "first", "second", "last"];
        assert!(cached.separate_bound().unwrap());
        assert_eq!(consumer_names(&cached.joined().unwrap()), expected);
        // A cache already split by an earlier build may still have an
        // invalid entry. Its position must count even when it is dropped.
        cached.bound_consumers[0].consumer = RawValue::from_string("null".into()).unwrap();
        assert_eq!(
            consumer_names(&cached.joined().unwrap()),
            ["app", "second", "last"]
        );
    }

    #[test]
    fn an_earlier_control_planes_incomplete_bindings_are_omitted_live_and_offline() {
        let pki = Pki::new(None);
        let mut snap = bound_snapshot(9, false);
        let mut cfg: serde_json::Value = serde_json::from_slice(&snap.config).unwrap();
        cfg["consumers"][1]["labels"] = serde_json::json!({"_fuseone_subscription":"s1"});
        cfg["consumers"][2]["labels"] = serde_json::json!({"_fuseone_service":"  "});
        snap.config = serde_json::to_vec(&cfg).unwrap();
        let cp = Server::start(&pki, Some(snap));
        let store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        assert_eq!(served_consumers(&store), ["app", "app2"]);
        let cache = std::fs::read_to_string(pki.path("cache.json")).unwrap();
        let cached: Cached = serde_json::from_str(&cache).unwrap();
        assert_eq!(consumer_names(&cached.joined().unwrap()), ["app", "app2"]);
        assert!(!cache.contains("fo_bound_a") && !cache.contains("k-bound-partner"));
    }

    #[test]
    fn upgrading_offline_moves_bound_consumers_out_of_the_previous_versions_cache() {
        for secrets in [false, true] {
            let pki = Pki::new(None);
            let path = pki.path("cache.json");
            let config: serde_json::Value =
                serde_json::from_slice(&bound_snapshot(7, secrets).config).unwrap();
            let old = serde_json::json!({"revision": 7, "environment": "prod", "config": config});
            std::fs::write(&path, old.to_string()).unwrap();

            let store =
                start_dp(pki.data_plane(&closed_port(), Duration::from_millis(500))).unwrap();
            assert_eq!(
                served_consumers(&store),
                ["app", "app2", "dev-a", "partner"]
            );
            let text = std::fs::read_to_string(&path).unwrap();
            assert_split(&text);
            assert!(!text.contains("hvs.PLAIN"));
            assert_eq!(mode(&path), 0o600);
        }
    }

    #[test]
    fn upgrading_online_rewrites_the_previous_versions_cache() {
        let pki = Pki::new(None);
        let path = pki.path("cache.json");
        let config: serde_json::Value =
            serde_json::from_slice(&bound_snapshot(7, false).config).unwrap();
        let old = serde_json::json!({"revision": 7, "environment": "prod", "config": config});
        std::fs::write(&path, old.to_string()).unwrap();

        let cp = Server::start(&pki, Some(bound_snapshot(8, true)));
        let store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        assert_eq!(
            served_consumers(&store),
            ["app", "app2", "dev-a", "partner"]
        );
        let text = std::fs::read_to_string(&path).unwrap();
        assert_split(&text);
        let cached: Cached = serde_json::from_str(&text).unwrap();
        assert_eq!(cached.revision, 8);
        assert!(!text.contains("hvs.PLAIN"));
    }

    /// A revision the cache cannot take is still served; the cache it
    /// replaces is dropped, so a restart never serves an older revision,
    /// a key since removed or a bound consumer inline.
    #[test]
    fn a_failed_cache_write_drops_the_previous_cache_and_still_serves() {
        let pki = Pki::new(None);
        let path = pki.path("cache.json");
        let mut cp = Server::start(&pki, Some(bound_snapshot(7, false)));
        let store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        let call = cp.next_call();
        assert!(path.exists());
        // The temporary file cannot be created.
        std::fs::create_dir(path.with_extension("tmp")).unwrap();
        let mut next = bound_snapshot(8, false);
        let mut config: serde_json::Value = serde_json::from_slice(&next.config).unwrap();
        config["consumers"].as_array_mut().unwrap().remove(1);
        next.config = serde_json::to_vec(&config).unwrap();
        cp.push(&call, next);
        let deadline = Instant::now() + Duration::from_secs(10);
        while served_consumers(&store) != ["app", "app2", "partner"] {
            assert!(
                Instant::now() < deadline,
                "serving {:?}",
                served_consumers(&store)
            );
            std::thread::sleep(Duration::from_millis(20));
        }
        assert!(!path.exists(), "the previous cache is kept");
    }

    /// A cache of an earlier version with bound consumers inline that
    /// cannot be rewritten is not served, and is removed: the start fails
    /// instead, and an earlier version started next finds no cache.
    #[test]
    fn a_previous_versions_cache_that_cannot_be_rewritten_is_not_served() {
        let pki = Pki::new(None);
        let path = pki.path("cache.json");
        let config: serde_json::Value =
            serde_json::from_slice(&bound_snapshot(7, false).config).unwrap();
        let old = serde_json::json!({"revision": 7, "environment": "prod", "config": config});
        std::fs::write(&path, old.to_string()).unwrap();
        // The temporary file cannot be created.
        std::fs::create_dir(path.with_extension("tmp")).unwrap();
        let started = start_dp(pki.data_plane(&closed_port(), Duration::from_millis(500)));
        assert!(
            started.is_err(),
            "a cache with bound consumers inline was served"
        );
        assert!(
            !path.exists(),
            "the cache with bound consumers inline is kept"
        );
    }

    #[test]
    fn reconnects_saying_which_revision_it_serves() {
        let pki = Pki::new(None);
        let mut cp = Server::start(&pki, Some(routes(7, &["a"])));
        let store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        drop(cp.next_call()); // the stream ends

        let again = cp.next_call();
        assert_eq!(again.req.known_revision, 7);
        cp.push(&again, routes(9, &["c"]));
        eventually(&store, &["c"]);
    }

    /// Each report names the stream of the Watch call whose snapshot it
    /// answers: the control plane confirms a revision applied by it.
    #[test]
    fn reports_name_the_stream_of_their_watch_call() {
        let pki = Pki::new(None);
        let mut cp = Server::start(&pki, Some(routes(7, &["a"])));
        let _store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        let call = cp.next_call();
        assert!(!call.stream.is_empty());
        let r = cp.next_report();
        assert_eq!((r.serving, r.stream.as_str()), (7, call.stream.as_str()));
        cp.push(&call, routes(8, &["a", "b"]));
        let r = cp.next_report();
        assert_eq!((r.serving, r.stream.as_str()), (8, call.stream.as_str()));
    }

    /// A new Watch call forgets the stream of the one before: its reports
    /// name its own, or none from a control plane that sends none, even
    /// when the revision served is the same.
    #[test]
    fn a_new_watch_call_reports_its_own_stream_only() {
        let pki = Pki::new(None);
        let mut cp = Server::start(&pki, Some(routes(7, &["a"])));
        let _store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        let first = cp.next_call();
        assert_eq!(cp.next_report().stream, first.stream);

        drop(first); // the stream ends
        let second = cp.next_call();
        assert_ne!(second.stream, "");
        let r = cp.next_report();
        assert_eq!((r.serving, r.stream.as_str()), (7, second.stream.as_str()));

        cp.stamp_streams(false); // an earlier control plane
        drop(second);
        let third = cp.next_call();
        assert_eq!(third.stream, "");
        let r = cp.next_report();
        assert_eq!((r.serving, r.stream.as_str()), (7, ""));
    }

    /// The report of a first snapshot refused still names its stream.
    #[test]
    fn a_refused_first_snapshot_is_reported_with_its_stream() {
        let pki = Pki::new(None);
        let mut bad = routes(7, &["a"]);
        bad.config = b"{not json".to_vec();
        let mut cp = Server::start(&pki, Some(bad));
        let dp = pki.data_plane(&cp.addr, Duration::from_secs(3));
        let started = std::thread::spawn(move || start_dp(dp).map(|_| ()));
        let call = cp.next_call();
        let r = cp.next_report();
        assert_eq!((r.serving, r.refused), (0, 7));
        assert_eq!(r.stream, call.stream);
        assert!(started.join().unwrap().is_err());
    }

    /// The stream id belongs to the Watch call: never to the cache.
    #[test]
    fn the_cache_never_holds_the_stream() {
        let pki = Pki::new(None);
        let path = pki.path("cache.json");
        let mut cp = Server::start(&pki, Some(routes(7, &["a"])));
        let _store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        let call = cp.next_call();
        assert_eq!(cp.next_report().stream, call.stream);
        let cached = std::fs::read_to_string(&path).unwrap();
        assert!(cached.contains("\"routes\""));
        assert!(
            !cached.contains(&call.stream),
            "the cache holds the stream id"
        );
    }

    #[test]
    fn starts_from_the_cache_while_the_control_plane_is_down() {
        let pki = Pki::new(None);
        let mut cp = Server::start(&pki, Some(routes(7, &["a"])));
        let store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        let call = cp.next_call();
        cp.push(&call, routes(8, &["a", "b"]));
        eventually(&store, &["a", "b"]);
        // The cache is written before the new revision is served.

        let down = pki.data_plane(&closed_port(), Duration::from_millis(500));
        let store = start_dp(down).unwrap();
        assert_eq!(served(&store), ["a", "b"]);
    }

    #[test]
    fn upgrading_offline_scrubs_the_previous_versions_cache() {
        use std::os::unix::fs::PermissionsExt;
        let pki = Pki::new(None);
        let path = pki.path("cache.json");
        let mut config: serde_json::Value =
            serde_json::from_slice(&routes(7, &["a"]).config).unwrap();
        config["secrets"] = serde_json::json!([
            {"id": "vault/old", "uri": "http://vault", "prefix": "kv", "token": "fixture-token"},
            {"id": "aws/old", "secret_access_key": "fixture-aws", "session_token": "fixture-session"},
            {"id": "gcp/old", "auth_config": {"private_key": "fixture-gcp"}},
            {"id": "vault/ref", "token": "$env://TOKEN"}
        ]);
        let old = serde_json::json!({"revision": 7, "environment":"prod", "config":config});
        std::fs::write(&path, old.to_string()).unwrap();
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o600)).unwrap();

        let down = pki.data_plane(&closed_port(), Duration::from_millis(500));
        let store = start_dp(down).unwrap();
        assert_eq!(served(&store), ["a"]);
        let text = std::fs::read_to_string(&path).unwrap();
        assert!(
            !text.contains("fixture-"),
            "legacy cache not migrated on offline start"
        );
        assert!(text.contains("$env://TOKEN"));
        let saved: Cached = serde_json::from_str(&text).unwrap();
        assert_eq!(saved.revision, 7);
        assert_eq!(saved.unavailable_managers.len(), 3);
        assert!(!saved.unavailable_managers.contains("vault/ref"));
        assert_eq!(saved.environment, "prod");
        assert_eq!(
            std::fs::metadata(path).unwrap().permissions().mode() & 0o777,
            0o600
        );
    }

    #[test]
    fn offline_cache_does_not_contact_a_manager_missing_its_token() {
        let pki = Pki::new(None);
        let probe = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        probe.set_nonblocking(true).unwrap();
        let mut config: serde_json::Value =
            serde_json::from_slice(&routes(9, &["a"]).config).unwrap();
        config["secrets"] = serde_json::json!([{
            "id": "vault/1", "prefix": "kv", "token": "fixture-token",
            "uri": format!("http://{}", probe.local_addr().unwrap()), "timeout": 0.1
        }]);
        config["routes"][0]["plugins"] = serde_json::json!({
            "response-rewrite": {"headers": {"X-Example": "$secret://vault/1/path/field"}}
        });
        tokio::runtime::Runtime::new()
            .unwrap()
            .block_on(write_cache(
                &pki.path("cache.json"),
                9,
                "prod",
                &config.to_string(),
                0,
                None,
            ))
            .unwrap();
        let down = pki.data_plane(&closed_port(), Duration::from_millis(500));
        let _store = start_dp(down).unwrap();
        assert!(
            matches!(probe.accept(), Err(e) if e.kind() == std::io::ErrorKind::WouldBlock),
            "a manager with its credentials omitted tried to fetch"
        );
    }

    #[test]
    fn managers_recover_on_the_same_revision_after_an_offline_start() {
        use std::io::{BufRead, BufReader, Write};
        let pki = Pki::new(None);
        let mut cp = Server::start(&pki, None);
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let uri = format!("http://{}", listener.local_addr().unwrap());
        let fixture = std::thread::spawn(move || {
            for (path, token, field) in [
                ("local", "env-fixture", "from-ref"),
                ("remote", "inline-fixture", "from-snapshot"),
            ] {
                let (mut s, _) = listener.accept().unwrap();
                s.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
                let headers: Vec<_> = BufReader::new(&s)
                    .lines()
                    .map_while(Result::ok)
                    .take_while(|line| !line.is_empty())
                    .collect();
                assert!(headers[0].starts_with(&format!("GET /v1/kv/{path} ")));
                assert!(headers
                    .iter()
                    .any(|h| h.eq_ignore_ascii_case(&format!("X-Vault-Token: {token}"))));
                let body = serde_json::json!({"data":{"key":field}}).to_string();
                write!(s, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",body.len()).unwrap();
            }
        });
        std::env::set_var("FOGW_TEST_CP_RESTORE_TOKEN", "env-fixture");
        let mut snap = routes(19, &["a"]);
        let mut config: serde_json::Value = serde_json::from_slice(&snap.config).unwrap();
        config["secrets"] = serde_json::json!([
            {"id": "vault/local", "uri":uri, "prefix":"kv", "token":"$env://FOGW_TEST_CP_RESTORE_TOKEN"},
            {"id": "vault/remote", "uri":uri, "prefix":"kv", "token":"inline-fixture"}
        ]);
        config["consumers"] = serde_json::json!([
            {"username":"env-user","plugins":{"key-auth":{"key":"$secret://vault/local/local/key"}}},
            {"username":"cp-user","plugins":{"key-auth":{"key":"$secret://vault/remote/remote/key"}}}
        ]);
        snap.config = serde_json::to_vec(&config).unwrap();
        let path = pki.path("cache.json");
        cp.rt
            .block_on(write_cache(&path, 19, "prod", &config.to_string(), 0, None))
            .unwrap();

        // No snapshot arrives on the first stream. Only the reference works offline.
        let store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(1))).unwrap();
        assert!(store.load().consumers.by_api_key.contains_key("from-ref"));
        assert!(!store
            .load()
            .consumers
            .by_api_key
            .contains_key("from-snapshot"));
        let first = cp.next_call();
        let call = if first.req.known_revision == 0 {
            cp.next_call()
        } else {
            first
        };
        assert_eq!(call.req.known_revision, 19);
        cp.push(&call, snap);
        assert_eq!(cp.next_report().serving, 19);
        let live = store.load();
        assert!(live.consumers.by_api_key.contains_key("from-ref"));
        assert!(live.consumers.by_api_key.contains_key("from-snapshot"));
        fixture.join().unwrap();
        let text = std::fs::read_to_string(path).unwrap();
        for value in ["inline-fixture", "env-fixture", "from-ref", "from-snapshot"] {
            assert!(!text.contains(value));
        }
        assert!(text.contains("$env://FOGW_TEST_CP_RESTORE_TOKEN"));
    }

    #[test]
    fn without_a_cache_an_unreachable_control_plane_fails_the_start() {
        let pki = Pki::new(None);
        let started = Instant::now();
        let err = start_dp(pki.data_plane(&closed_port(), Duration::from_millis(500)))
            .err()
            .expect("started");
        assert!(err.contains("control plane"), "{err}");
        assert!(started.elapsed() < Duration::from_secs(5));
    }

    #[test]
    fn trusts_only_the_control_planes_ca() {
        let pki = Pki::new(Some(&Ca::new("someone else")));
        let cp = Server::start(&pki, Some(routes(7, &["a"])));
        let err = start_dp(pki.data_plane(&cp.addr, Duration::from_millis(1500)))
            .err()
            .expect("started");
        assert!(err.contains("certificate verify failed"), "{err}");
    }

    #[test]
    fn offline_restart_keeps_the_tls_certificate_without_the_manager_token() {
        use std::os::unix::fs::PermissionsExt;
        let pki = Pki::new(None);
        let (cert, key) = crate::tls::testcert::self_signed(&["offline.example.com"]);
        let mut snap = routes(11, &["a"]);
        let mut config: serde_json::Value = serde_json::from_slice(&snap.config).unwrap();
        config["ssls"] = serde_json::json!([
            {"id":"offline", "cert":cert, "key":key, "snis":["offline.example.com"]}
        ]);
        config["secrets"] = serde_json::json!([
            {"id":"vault/1","uri":"http://vault","prefix":"kv","token":"fixture-vault-inline"}
        ]);
        snap.config = serde_json::to_vec(&config).unwrap();
        let cp = Server::start(&pki, Some(snap));
        let online = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
        assert!(online.load().tls.lookup("offline.example.com").is_some());
        let path = pki.path("cache.json");
        let text = std::fs::read_to_string(&path).unwrap();
        assert!(!text.contains("fixture-vault-inline"));
        assert_eq!(
            std::fs::metadata(path).unwrap().permissions().mode() & 0o777,
            0o600
        );
        let offline = start_dp(pki.data_plane(&closed_port(), Duration::from_millis(500))).unwrap();
        assert!(offline.load().tls.lookup("offline.example.com").is_some());
        assert_eq!(served(&offline), ["a"]);
    }

    #[test]
    fn serves_certificates_with_readable_keys_only() {
        let (cert, key) = crate::tls::testcert::self_signed(&["good.example.com"]);
        let (ref_cert, ref_key) = crate::tls::testcert::self_signed(&["ref.example.com"]);
        let (upper_cert, upper_key) = crate::tls::testcert::self_signed(&["upper.example.com"]);
        std::env::set_var("FOGW_TEST_CP_TLS_KEY", ref_key);
        std::env::set_var("FOGW_TEST_CP_TLS_KEY_UPPER", upper_key);
        let pki = Pki::new(None);
        let mut snap = routes(7, &["a"]);
        let mut config: serde_json::Value = serde_json::from_slice(&snap.config).unwrap();
        config["ssls"] = serde_json::json!([
            {"id": "good", "cert": cert, "key": key, "snis": ["good.example.com"]},
            // APISIX-encrypted, or still sealed: not a PEM key
            {"id": "encrypted", "cert": cert, "key": "c2VjcmV0", "snis": ["enc.example.com"]},
            // no key at all
            {"id": "keyless", "cert": cert, "snis": ["nokey.example.com"]},
            // a secret reference, resolved after
            {"id": "ref", "cert": ref_cert, "key": "$env://FOGW_TEST_CP_TLS_KEY", "snis": ["ref.example.com"]},
            // the prefix in any case, as the resolver reads it
            {"id": "upper", "cert": upper_cert, "key": "$ENV://FOGW_TEST_CP_TLS_KEY_UPPER", "snis": ["upper.example.com"]}
        ]);
        snap.config = serde_json::to_vec(&config).unwrap();
        let _cp = Server::start(&pki, Some(snap));
        let store = start_dp(pki.data_plane(&_cp.addr, Duration::from_secs(10))).unwrap();
        let cfg = store.load();
        assert!(cfg.warnings.is_empty(), "{:?}", cfg.warnings);
        assert!(cfg.tls.lookup("good.example.com").is_some());
        assert!(
            cfg.tls.lookup("ref.example.com").is_some(),
            "resolved later"
        );
        assert!(cfg.tls.lookup("upper.example.com").is_some(), "$ENV://");
        assert!(cfg.tls.lookup("enc.example.com").is_none());
        assert!(cfg.tls.lookup("nokey.example.com").is_none());
        assert_eq!(served(&store), ["a"]);
    }

    #[test]
    fn failures_are_described_once() {
        let io = std::io::Error::other("failed to lookup address information");
        let status = tonic::Status::from_error(Box::new(io));
        let text = describe(&status);
        assert_eq!(text.matches("failed to lookup").count(), 1, "{text}");
    }

    #[test]
    fn a_bad_certificate_file_fails_at_once() {
        let pki = Pki::new(None);
        let mut cp = pki.data_plane("127.0.0.1:1", Duration::from_secs(30));
        cp.key = Path::new("/nonexistent").into();
        let started = Instant::now();
        assert!(start_dp(cp).is_err());
        assert!(started.elapsed() < Duration::from_secs(2));
    }

    // --- --control-plane-cache-start=refuse --------------------------------

    fn refusing(pki: &Pki, endpoint: &str, timeout: Duration) -> ControlPlane {
        ControlPlane {
            cache_start: CacheStart::Refuse,
            plans: false,
            ..pki.data_plane(endpoint, timeout)
        }
    }

    /// The cache of the previous release: bound consumers inline,
    /// credentials included.
    fn earlier_cache(path: &Path, revision: u64) -> Vec<u8> {
        let config: serde_json::Value =
            serde_json::from_slice(&bound_snapshot(revision, true).config).unwrap();
        let old =
            serde_json::json!({"revision": revision, "environment": "prod", "config": config})
                .to_string()
                .into_bytes();
        std::fs::write(path, &old).unwrap();
        old
    }

    /// A cache this version wrote online.
    fn split_cache(path: &Path, snap: &ConfigSnapshot) -> Vec<u8> {
        let config = std::str::from_utf8(&snap.config).unwrap();
        tokio::runtime::Runtime::new()
            .unwrap()
            .block_on(write_cache(
                path,
                snap.revision,
                &snap.environment,
                config,
                0,
                None,
            ))
            .unwrap();
        std::fs::read(path).unwrap()
    }

    /// The error of a start that must fail, within `within`.
    fn refused_within(cp: ControlPlane, within: Duration) -> String {
        let (tx, rx) = std::sync::mpsc::channel();
        std::thread::spawn(move || {
            let _ = tx.send(start_dp(cp).err());
        });
        rx.recv_timeout(within)
            .expect("the start did not end")
            .expect("started without a snapshot applied in this run")
    }

    /// No content of the cache or of a snapshot in the error.
    fn assert_stable(err: &str) {
        assert!(err.contains("not served"), "{err}");
        for secret in ["k-app", "fo_bound", "k-bound", "hvs.PLAIN", "_fuseone_"] {
            assert!(!err.contains(secret), "{secret} in the error: {err}");
        }
    }

    #[test]
    fn refusing_the_cache_keeps_a_split_cache_intact_without_the_control_plane() {
        let pki = Pki::new(None);
        let path = pki.path("cache.json");
        let before = split_cache(&path, &bound_snapshot(7, true));
        let geoip = geoip_cache(&path);
        std::fs::write(&geoip, b"kept database").unwrap();
        let err = refused_within(
            refusing(&pki, &closed_port(), Duration::from_millis(500)),
            Duration::from_secs(10),
        );
        assert_stable(&err);
        assert_eq!(std::fs::read(&path).unwrap(), before);
        assert_eq!(std::fs::read(&geoip).unwrap(), b"kept database");
    }

    #[test]
    fn refusing_the_cache_still_migrates_an_earlier_versions_cache() {
        let pki = Pki::new(None);
        let path = pki.path("cache.json");
        earlier_cache(&path, 7);
        let err = refused_within(
            refusing(&pki, &closed_port(), Duration::from_millis(500)),
            Duration::from_secs(10),
        );
        assert_stable(&err);
        let text = std::fs::read_to_string(&path).unwrap();
        assert_split(&text);
        assert!(!text.contains("hvs.PLAIN"));
        assert_eq!(mode(&path), 0o600);
        let cached: Cached = serde_json::from_str(&text).unwrap();
        assert_eq!(cached.revision, 7);
    }

    /// A migration that cannot be written leaves the file as it was, says
    /// so, and serves nothing.
    #[test]
    fn refusing_the_cache_leaves_a_migration_it_cannot_write_pending() {
        let pki = Pki::new(None);
        let path = pki.path("cache.json");
        let old = earlier_cache(&path, 7);
        // The temporary file cannot be created.
        let tmp = path.with_extension("tmp");
        std::fs::create_dir(&tmp).unwrap();
        let err = refused_within(
            refusing(&pki, &closed_port(), Duration::from_millis(500)),
            Duration::from_secs(10),
        );
        assert_stable(&err);
        assert!(err.contains("migration is pending"), "{err}");
        assert!(err.contains("earlier version"), "{err}");
        assert_eq!(std::fs::read(&path).unwrap(), old, "the cache was changed");
        assert!(tmp.is_dir(), "the temporary path was removed");
    }

    #[test]
    fn refusing_the_cache_follows_no_link() {
        use std::os::unix::fs::symlink;
        let pki = Pki::new(None);
        let path = pki.path("cache.json");
        let target = pki.path("elsewhere.json");
        let old = earlier_cache(&target, 7);
        symlink(&target, &path).unwrap();
        let err = refused_within(
            refusing(&pki, &closed_port(), Duration::from_millis(500)),
            Duration::from_secs(10),
        );
        assert_stable(&err);
        assert!(err.contains("migration is pending"), "{err}");
        assert!(std::fs::symlink_metadata(&path).unwrap().is_symlink());
        assert_eq!(std::fs::read(&target).unwrap(), old);

        // Nor a broken one.
        std::fs::remove_file(&path).unwrap();
        symlink(pki.path("missing.json"), &path).unwrap();
        let err = refused_within(
            refusing(&pki, &closed_port(), Duration::from_millis(500)),
            Duration::from_secs(10),
        );
        assert!(err.contains("migration is pending"), "{err}");
        assert!(std::fs::symlink_metadata(&path).unwrap().is_symlink());
        assert!(!pki.path("missing.json").exists());
    }

    #[test]
    fn refusing_the_cache_opens_no_special_file() {
        use std::os::unix::fs::FileTypeExt;
        let pki = Pki::new(None);
        let path = pki.path("cache.json");
        let c = std::ffi::CString::new(path.to_str().unwrap()).unwrap();
        assert_eq!(unsafe { libc::mkfifo(c.as_ptr(), 0o600) }, 0);
        let err = refused_within(
            refusing(&pki, &closed_port(), Duration::from_millis(500)),
            Duration::from_secs(10),
        );
        assert!(err.contains("migration is pending"), "{err}");
        assert!(std::fs::symlink_metadata(&path)
            .unwrap()
            .file_type()
            .is_fifo());
    }

    /// Only a snapshot applied in this run starts the data plane: what the
    /// cache held and the revision no longer has is never served.
    #[test]
    fn refusing_the_cache_starts_on_the_revision_received() {
        let pki = Pki::new(None);
        let path = pki.path("cache.json");
        split_cache(&path, &bound_snapshot(7, false));
        let mut next = bound_snapshot(8, false);
        let mut config: serde_json::Value = serde_json::from_slice(&next.config).unwrap();
        config["consumers"].as_array_mut().unwrap().remove(0); // app and its key
        next.config = serde_json::to_vec(&config).unwrap();
        let cp = Server::start(&pki, Some(next));
        let store = start_dp(refusing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
        assert_eq!(served_consumers(&store), ["app2", "dev-a", "partner"]);
        let text = std::fs::read_to_string(&path).unwrap();
        assert!(!text.contains("k-app\""), "the removed key is still cached");
        let cached: Cached = serde_json::from_str(&text).unwrap();
        assert_eq!(cached.revision, 8);
    }

    /// A control plane that answers the stream but sends nothing does not
    /// start the data plane.
    #[test]
    fn refusing_the_cache_fails_against_a_silent_control_plane() {
        let pki = Pki::new(None);
        let path = pki.path("cache.json");
        let before = split_cache(&path, &bound_snapshot(7, false));
        let mut cp = Server::start(&pki, None);
        let err = refused_within(
            refusing(&pki, &cp.addr, Duration::from_secs(1)),
            Duration::from_secs(10),
        );
        assert_stable(&err);
        let call = cp.next_call();
        assert_eq!(
            call.req.known_revision, 0,
            "the cache revision was taken as known"
        );
        assert_eq!(std::fs::read(&path).unwrap(), before);
    }

    /// Nor does one whose revision cannot be applied.
    #[test]
    fn refusing_the_cache_fails_against_a_revision_that_cannot_be_applied() {
        let pki = Pki::new(None);
        let path = pki.path("cache.json");
        let before = split_cache(&path, &bound_snapshot(7, false));
        let mut bad = routes(9, &["b"]);
        bad.config = b"{\"routes\": 5}".to_vec();
        let _cp = Server::start(&pki, Some(bad));
        let err = refused_within(
            refusing(&pki, &_cp.addr, Duration::from_secs(1)),
            Duration::from_secs(10),
        );
        assert_stable(&err);
        assert!(err.contains("revision 9 refused"), "{err}");
        assert_eq!(std::fs::read(&path).unwrap(), before);
    }

    /// Once started, the data plane follows the control plane as always:
    /// it keeps serving while it is away, and takes what comes next.
    #[test]
    fn once_started_refusing_the_cache_follows_through_a_disconnection() {
        let pki = Pki::new(None);
        let mut cp = Server::start(&pki, Some(routes(7, &["a"])));
        let store = start_dp(refusing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
        assert_eq!(served(&store), ["a"]);
        drop(cp.next_call()); // the stream ends
        let again = cp.next_call();
        assert_eq!(again.req.known_revision, 7);
        cp.push(&again, routes(9, &["c"]));
        eventually(&store, &["c"]);
        drop(again);
        drop(cp);
        std::thread::sleep(Duration::from_millis(1500));
        assert_eq!(served(&store), ["c"]);
    }

    /// The image label declares what this version supports, token by token.
    #[test]
    fn the_image_declares_what_this_version_supports() {
        let dockerfile =
            std::fs::read_to_string(concat!(env!("CARGO_MANIFEST_DIR"), "/Dockerfile")).unwrap();
        let last = dockerfile.rsplit("\nFROM ").next().unwrap();
        let label = last
            .lines()
            .find_map(|l| l.strip_prefix("LABEL io.fuseone.gw.capabilities="))
            .expect("the final stage has no capabilities label");
        let tokens: Vec<&str> = label.trim_matches('"').split(' ').collect();
        let mut want = crate::plugins::CAPABILITIES.to_vec();
        want.push(CACHE_START_REFUSE_CAPABILITY);
        assert_eq!(tokens, want);
    }

    // Plan protection, on streams that announce api-plans.
    mod plans_stream {
        use super::*;
        use crate::plans::Grant;

        const ENV_ID: &str = "00000000-0000-4000-8000-00000000e001";
        const API: &str = "00000000-0000-4000-8000-0000000000a1";
        const GOLD: &str = "00000000-0000-4000-8000-0000000000b1";
        const MIN: i64 = 60_000;

        fn now_ms() -> i64 {
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_millis() as i64
        }

        fn announcing(pki: &Pki, endpoint: &str, timeout: Duration) -> ControlPlane {
            let mut cp = pki.data_plane(endpoint, timeout);
            cp.plans = true;
            cp
        }

        fn lease(revision: u64, generation: u64, issued: i64, not_after: i64) -> pb::AccessLease {
            pb::AccessLease {
                environment_id: ENV_ID.into(),
                config_revision: revision,
                access_generation: generation,
                issued_at_unix_ms: issued,
                not_after_unix_ms: not_after,
            }
        }

        /// Route `a` and a manifest closing the API: a whole plan set.
        /// `broken` names a plan the set does not hold.
        fn variant(revision: u64, generation: u64, broken: bool) -> ConfigSnapshot {
            let mut snap = routes(revision, &["a"]);
            let mut config: serde_json::Value = serde_json::from_slice(&snap.config).unwrap();
            let pairs = if broken {
                serde_json::json!([{"plan_id": GOLD, "revision": 1}])
            } else {
                serde_json::json!([])
            };
            config["plan_manifests"] = serde_json::json!([{"id": API,
                "deployment_id": "00000000-0000-4000-8000-0000000000f1", "deployment_revision": 1,
                "key_header": "apikey", "key_query": null, "upstream_authorization": "reserved",
                "previous_key_headers": [], "filter": null, "plans": pairs}]);
            config["plans"] = serde_json::json!([]);
            config["plan_access"] = serde_json::json!([]);
            snap.config = serde_json::to_vec(&config).unwrap();
            snap.access_generation = generation;
            snap
        }

        fn leased(revision: u64, generation: u64) -> ConfigSnapshot {
            let mut snap = variant(revision, generation, false);
            let now = now_ms();
            snap.lease = Some(lease(revision, generation, now, now + 5 * MIN));
            snap
        }

        fn renewal(revision: u64, generation: u64, not_after: i64) -> ConfigSnapshot {
            ConfigSnapshot {
                environment: "prod".into(),
                lease_renewal: Some(lease(revision, generation, now_ms(), not_after)),
                ..Default::default()
            }
        }

        /// Sends `snap` on `call`'s stream as it is, without making it
        /// what a new call gets.
        fn send(cp: &Server, call: &Call, mut snap: ConfigSnapshot) {
            snap.stream = call.stream.clone();
            cp.rt.block_on(call.tx.send(Ok(snap))).unwrap();
        }

        fn grant(store: &Store) -> Option<Grant> {
            store.load().access.lease().map(|l| l.grant().clone())
        }

        fn wait_for(what: &str, mut ok: impl FnMut() -> bool) {
            let deadline = Instant::now() + Duration::from_secs(10);
            while !ok() {
                assert!(Instant::now() < deadline, "waiting for {what}");
                std::thread::sleep(Duration::from_millis(20));
            }
        }

        fn quiet(cp: &mut Server, d: Duration) -> Option<ApplyReport> {
            cp.rt
                .block_on(async { tokio::time::timeout(d, cp.reports.recv()).await })
                .ok()
                .flatten()
        }

        #[test]
        fn the_watch_request_announces_a_start_that_refuses_the_cache() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(routes(1, &["a"])));
            let mut dp = announcing(&pki, &cp.addr, Duration::from_secs(10));
            dp.cache_start = CacheStart::Refuse;
            let _store = start_dp(dp).unwrap();
            let call = cp.next_call();
            assert_eq!(
                call.req.capabilities,
                [
                    "consumer-service-binding",
                    "api-plans",
                    CACHE_START_REFUSE_CAPABILITY
                ]
            );
        }

        /// The first report of `cp` that `ok` takes, within 10 s.
        fn report_until(
            cp: &mut Server,
            what: &str,
            ok: impl Fn(&ApplyReport) -> bool,
        ) -> ApplyReport {
            let deadline = Instant::now() + Duration::from_secs(10);
            loop {
                let left = deadline.saturating_duration_since(Instant::now());
                let r = quiet(cp, left).unwrap_or_else(|| panic!("waiting for {what}"));
                if ok(&r) {
                    return r;
                }
            }
        }

        /// A cache that can neither be written nor removed leaves an earlier
        /// configuration for a start without the control plane: the gateway
        /// serves what it received, tells the control plane so without
        /// confirming the access generation, and confirms it again once the
        /// cache is written.
        #[test]
        fn a_cache_it_can_neither_write_nor_remove_withholds_the_confirmation_until_written() {
            let pki = Pki::new(None);
            let path = pki.path("cache.json");
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let call = cp.next_call();
            let r = cp.next_report();
            assert_eq!((r.serving, r.confirmed_access_generation), (7, 3));
            assert!(r.errors.is_empty(), "{:?}", r.errors);
            // Neither the temporary file can be created nor the cache removed.
            std::fs::remove_file(&path).unwrap();
            std::fs::create_dir(&path).unwrap();
            std::fs::write(path.join("kept"), "an earlier configuration").unwrap();
            std::fs::create_dir(path.with_extension("tmp")).unwrap();
            send(&cp, &call, leased(8, 4));
            let r = report_until(&mut cp, "the report of revision 8", |r| r.serving == 8);
            assert_eq!(
                (r.serving, r.refused, r.confirmed_access_generation),
                (8, 0, 0)
            );
            assert_eq!(r.errors, [CACHE_UNSAFE_ERROR]);
            let told = r.errors.join(" ");
            let dir = pki.path("").display().to_string();
            assert!(!told.contains(&dir) && !told.contains("os error"), "{told}");
            // What was received is served, with its protection.
            wait_for("revision 8 served", || {
                grant(&store).is_some_and(|g| g.config_revision == 8)
            });
            // A renewal is not taken while the cache is unsafe.
            let before = grant(&store).unwrap();
            send(&cp, &call, renewal(8, 4, now_ms() + 9 * MIN));
            std::thread::sleep(Duration::from_millis(300));
            assert_eq!(grant(&store).unwrap(), before, "a renewal was taken");
            // The fault resolved: written, and confirmed again.
            std::fs::remove_dir_all(&path).unwrap();
            std::fs::remove_dir(path.with_extension("tmp")).unwrap();
            let r = report_until(&mut cp, "a clean report", |r| r.errors.is_empty());
            assert_eq!((r.serving, r.confirmed_access_generation), (8, 4));
            let cached: Cached =
                serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
            assert_eq!(cached.revision, 8);
        }

        /// A lease this clock cannot take (off by more than the bound) is
        /// not confirmed: the control plane must not count the gateway as
        /// one that enforces the adhesion, though it serves the snapshot.
        #[test]
        fn a_lease_it_cannot_take_is_not_confirmed() {
            let pki = Pki::new(None);
            let mut snap = variant(7, 3, false);
            let issued = now_ms() - 2 * MIN;
            snap.lease = Some(lease(7, 3, issued, issued + 5 * MIN));
            let mut cp = Server::start(&pki, Some(snap));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let r = cp.next_report();
            assert_eq!(
                (r.serving, r.refused, r.confirmed_access_generation),
                (7, 0, 0)
            );
            assert!(grant(&store).is_none(), "a lease was taken");
        }

        /// A cache that cannot be written but is removed leaves nothing
        /// to start from: nothing to tell, the confirmation stands.
        #[test]
        fn a_cache_it_cannot_write_but_removes_keeps_the_confirmation() {
            let pki = Pki::new(None);
            let path = pki.path("cache.json");
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let _store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let call = cp.next_call();
            cp.next_report();
            std::fs::create_dir(path.with_extension("tmp")).unwrap();
            send(&cp, &call, leased(8, 4));
            let r = report_until(&mut cp, "the report of revision 8", |r| r.serving == 8);
            assert_eq!((r.confirmed_access_generation, r.errors.len()), (4, 0));
            assert!(!path.exists(), "the earlier cache is kept");
        }

        #[test]
        fn the_watch_request_announces_api_plans_when_it_enforces_them() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(routes(1, &["a"])));
            let _store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let call = cp.next_call();
            assert_eq!(
                call.req.capabilities,
                ["consumer-service-binding", "api-plans"]
            );
        }

        #[test]
        fn takes_the_first_lease_with_the_snapshot_it_applied_and_confirms_its_generation() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let r = cp.next_report();
            assert_eq!(
                (r.serving, r.confirmed_access_generation, r.refused),
                (7, 3, 0)
            );
            assert!(r.errors.is_empty(), "{:?}", r.errors);
            let g = grant(&store).expect("no lease");
            assert_eq!(
                (
                    g.environment_id.as_str(),
                    g.config_revision,
                    g.access_generation
                ),
                (ENV_ID, 7, 3)
            );
            assert!(store.load().access.admits_now());
        }

        #[test]
        fn plans_are_left_alone_unless_announced() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = start_dp(pki.data_plane(&cp.addr, Duration::from_secs(10))).unwrap();
            let r = cp.next_report();
            assert_eq!((r.serving, r.confirmed_access_generation), (7, 0));
            assert!(grant(&store).is_none());
        }

        #[test]
        fn a_lease_for_another_pair_or_from_a_clock_far_off_is_not_taken() {
            let now = now_ms();
            for (name, l) in [
                ("other generation", lease(7, 2, now, now + 5 * MIN)),
                ("other revision", lease(6, 3, now, now + 5 * MIN)),
                (
                    "issued long ago",
                    lease(7, 3, now - 10 * MIN, now + 10 * MIN),
                ),
                ("issued ahead", lease(7, 3, now + 10 * MIN, now + 20 * MIN)),
            ] {
                let pki = Pki::new(None);
                let mut snap = variant(7, 3, false);
                snap.lease = Some(l);
                let mut cp = Server::start(&pki, Some(snap));
                let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
                let r = cp.next_report();
                assert_eq!((r.serving, r.confirmed_access_generation), (7, 0), "{name}");
                assert!(grant(&store).is_none(), "{name}");
                assert!(!store.load().access.admits_now(), "{name}");
            }
        }

        #[test]
        fn a_renewal_replaces_the_lease_without_a_new_build_or_report() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let call = cp.next_call();
            cp.next_report();
            let built = store.load().revision;
            let until = now_ms() + 10 * MIN;
            send(&cp, &call, renewal(7, 3, until));
            wait_for("the renewal", || {
                grant(&store).is_some_and(|g| g.not_after_unix_ms == until)
            });
            assert_eq!(store.load().revision, built);
            assert!(quiet(&mut cp, Duration::from_millis(400)).is_none());
            // The cache holds it, with the configuration it is of.
            let cached: serde_json::Value =
                serde_json::from_str(&std::fs::read_to_string(pki.path("cache.json")).unwrap())
                    .unwrap();
            assert_eq!(cached["revision"], 7);
            assert_eq!(cached["access_generation"], 3);
            assert_eq!(cached["lease"]["not_after_unix_ms"], until);
        }

        #[test]
        fn a_renewal_that_does_not_fit_is_ignored() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let call = cp.next_call();
            cp.next_report();
            let first = grant(&store).unwrap();
            let until = now_ms() + 10 * MIN;
            let mut with_config = renewal(7, 3, until);
            with_config.config = routes(8, &["b"]).config;
            with_config.revision = 8;
            let mut other_stream = renewal(7, 3, until);
            other_stream.stream = "stream-0".into();
            for (name, snap) in [
                ("with a configuration", with_config),
                ("other generation", renewal(7, 2, until)),
                ("other revision", renewal(8, 3, until)),
                ("from long ago", {
                    let mut r = renewal(7, 3, until);
                    r.lease_renewal.as_mut().unwrap().issued_at_unix_ms = now_ms() - 10 * MIN;
                    r
                }),
            ] {
                send(&cp, &call, snap);
                assert!(
                    quiet(&mut cp, Duration::from_millis(300)).is_none(),
                    "{name}"
                );
                assert_eq!(grant(&store).as_ref(), Some(&first), "{name}");
                assert_eq!(served(&store), ["a"], "{name}");
            }
            // Sent as it is: a renewal naming another stream.
            cp.rt.block_on(call.tx.send(Ok(other_stream))).unwrap();
            assert!(quiet(&mut cp, Duration::from_millis(300)).is_none());
            assert_eq!(grant(&store).as_ref(), Some(&first));
        }

        #[test]
        fn a_new_generation_at_the_same_revision_is_applied_and_confirmed() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let call = cp.next_call();
            cp.next_report();
            cp.push(&call, variant(7, 4, false));
            let r = cp.next_report();
            // The lease was of generation 3: nothing to confirm yet.
            assert_eq!((r.serving, r.confirmed_access_generation), (7, 0));
            assert!(grant(&store).is_none());
            cp.push(&call, leased(7, 4));
            let r = cp.next_report();
            assert_eq!((r.serving, r.confirmed_access_generation), (7, 4));
            wait_for("the lease of generation 4", || {
                grant(&store).is_some_and(|g| g.access_generation == 4)
            });
        }

        #[test]
        fn a_new_generation_with_its_lease_is_never_served_without_it() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let call = cp.next_call();
            cp.next_report();
            // A reader the whole time, as calls in flight are: each
            // whole plan set it sees already holds the lease of its pair.
            let stop = Arc::new(std::sync::atomic::AtomicBool::new(false));
            let reader = {
                let (store, stop) = (store.clone(), stop.clone());
                std::thread::spawn(move || {
                    let mut without = 0u64;
                    while !stop.load(std::sync::atomic::Ordering::Relaxed) {
                        let built = store.load();
                        if built.access.ready() && built.access.lease().is_none() {
                            without += 1;
                        }
                    }
                    without
                })
            };
            for generation in 4..40 {
                cp.push(&call, leased(7, generation));
                let r = cp.next_report();
                assert_eq!((r.serving, r.confirmed_access_generation), (7, generation));
            }
            stop.store(true, std::sync::atomic::Ordering::Relaxed);
            assert_eq!(
                reader.join().unwrap(),
                0,
                "a plan set was served without its lease"
            );
        }

        #[test]
        fn a_plan_set_that_does_not_hold_together_confirms_no_generation() {
            let pki = Pki::new(None);
            let mut snap = variant(7, 3, true);
            let now = now_ms();
            snap.lease = Some(lease(7, 3, now, now + 5 * MIN));
            let mut cp = Server::start(&pki, Some(snap));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let r = cp.next_report();
            assert_eq!((r.serving, r.confirmed_access_generation), (7, 0));
            assert!(
                r.errors.iter().any(|e| e.starts_with("plan_manifests ")),
                "{:?}",
                r.errors
            );
            assert!(!store.load().access.admits_now());
        }

        #[test]
        #[cfg(target_os = "linux")]
        fn a_restart_offline_takes_the_cached_lease_with_its_configuration() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            cp.next_report();
            let live = grant(&store).unwrap();

            let down = announcing(&pki, &closed_port(), Duration::from_millis(500));
            let store = start_dp(down).unwrap();
            assert_eq!(served(&store), ["a"]);
            assert_eq!(grant(&store).as_ref(), Some(&live));
            assert!(store.load().access.admits_now());
        }

        #[test]
        fn a_restart_offline_with_an_expired_lease_admits_nothing() {
            let pki = Pki::new(None);
            let path = pki.path("cache.json");
            let config: serde_json::Value =
                serde_json::from_slice(&variant(7, 3, false).config).unwrap();
            let now = now_ms();
            let cached = serde_json::json!({"revision": 7, "environment": "prod", "config": config,
                "access_generation": 3,
                "lease": {"environment_id": ENV_ID, "config_revision": 7, "access_generation": 3,
                    "issued_at_unix_ms": now - 10 * MIN, "not_after_unix_ms": now - 5 * MIN,
                    "received_at_unix_ms": now - 10 * MIN}});
            std::fs::write(&path, cached.to_string()).unwrap();
            let store =
                start_dp(announcing(&pki, &closed_port(), Duration::from_millis(500))).unwrap();
            assert_eq!(served(&store), ["a"]);
            assert!(!store.load().access.admits_now());
        }

        #[test]
        fn a_cached_lease_of_another_pair_is_not_taken() {
            let pki = Pki::new(None);
            let path = pki.path("cache.json");
            let config: serde_json::Value =
                serde_json::from_slice(&variant(7, 3, false).config).unwrap();
            let now = now_ms();
            let cached = serde_json::json!({"revision": 7, "environment": "prod", "config": config,
                "access_generation": 3,
                "lease": {"environment_id": ENV_ID, "config_revision": 7, "access_generation": 2,
                    "issued_at_unix_ms": now, "not_after_unix_ms": now + 5 * MIN,
                    "received_at_unix_ms": now}});
            std::fs::write(&path, cached.to_string()).unwrap();
            let store =
                start_dp(announcing(&pki, &closed_port(), Duration::from_millis(500))).unwrap();
            assert_eq!(served(&store), ["a"]);
            assert!(grant(&store).is_none());
        }

        const DEPLOYMENT: &str = "00000000-0000-4000-8000-0000000000f1";

        /// `leased`, with route `a` bound to the API (and on a service
        /// that gives it its hosts), next to an unbound route `b`.
        fn bound_leased(revision: u64, generation: u64) -> ConfigSnapshot {
            let mut snap = leased(revision, generation);
            let mut config: serde_json::Value = serde_json::from_slice(&snap.config).unwrap();
            config["services"] = serde_json::json!([{"id": "svc", "hosts": ["orders.test"],
                "upstream": {"type": "roundrobin", "nodes": {"127.0.0.1:2": 1}}}]);
            config["routes"] = serde_json::json!([
                {"id": "a", "uri": "/orders", "methods": ["GET"], "service_id": "svc",
                    "plugins": {"proxy-rewrite": {"uri": "/internal"}},
                    "plan_binding": {"api_id": API, "deployment_id": DEPLOYMENT,
                        "deployment_revision": 1}},
                {"id": "b", "uri": "/b",
                    "upstream": {"type": "roundrobin", "nodes": {"127.0.0.1:1": 1}}}
            ]);
            snap.config = serde_json::to_vec(&config).unwrap();
            snap
        }

        /// The service, whether it reaches a backend, and the plugins of a
        /// served route.
        fn served_route(store: &Store, id: &str) -> (Option<String>, bool, Vec<&'static str>) {
            let snap = store.load();
            let r = snap
                .routes
                .iter()
                .find(|r| r.id == id)
                .unwrap_or_else(|| panic!("route {id} is not served"));
            let plugins = r.plugins.iter().map(|p| p.name()).collect();
            (r.service_id.clone(), r.balancer.is_some(), plugins)
        }

        /// What an earlier version reads in the cache: stubs only.
        fn assert_earlier_reads_stubs(text: &str) {
            let earlier: EarlierCache = serde_json::from_str(text).unwrap();
            let config: serde_json::Value = serde_json::from_str(earlier.config.get()).unwrap();
            for kind in ["plan_manifests", "plans", "plan_access"] {
                assert!(config.get(kind).is_none(), "{kind} in config: {config}");
            }
            let routes = config["routes"].as_array().unwrap();
            assert_eq!(routes.len(), 2);
            let a = &routes[0];
            assert_eq!(a["id"], "a");
            assert_eq!(a["uri"], "/orders");
            assert_eq!(a["methods"], serde_json::json!(["GET"]));
            assert_eq!(a["hosts"], serde_json::json!(["orders.test"]));
            for reach in ["service_id", "upstream", "upstream_id", "plugin_config_id"] {
                assert!(a.get(reach).is_none(), "the stub keeps {reach}: {a}");
            }
            let plugins = a["plugins"].as_object().unwrap();
            assert_eq!(plugins.len(), 1, "{a}");
            assert_eq!(plugins["fault-injection"]["abort"]["http_status"], 503);
            assert!(
                routes[1].get("upstream").is_some(),
                "route b is kept as it is"
            );
        }

        #[test]
        #[cfg(target_os = "linux")]
        fn the_cache_keeps_bound_routes_and_plan_kinds_out_of_an_earlier_versions_reach() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(bound_leased(7, 3)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            cp.next_report();
            assert!(served_route(&store, "a").0.is_some());
            let text = std::fs::read_to_string(pki.path("cache.json")).unwrap();
            assert_earlier_reads_stubs(&text);

            // This version, restarted offline, serves the real route and
            // takes the lease of the configuration as it received it.
            let live = grant(&store).unwrap();
            let store =
                start_dp(announcing(&pki, &closed_port(), Duration::from_millis(500))).unwrap();
            let (service, reaches, plugins) = served_route(&store, "a");
            assert_eq!(service.as_deref(), Some("svc"));
            assert!(reaches && plugins.contains(&"proxy-rewrite"), "{plugins:?}");
            assert_eq!(grant(&store).as_ref(), Some(&live));
            assert!(store.load().access.admits_now());
        }

        #[test]
        #[cfg(target_os = "linux")]
        fn a_gateway_that_does_not_enforce_plans_serves_the_stubs_of_the_cache() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(bound_leased(7, 3)));
            let _store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            cp.next_report();

            let store =
                start_dp(pki.data_plane(&closed_port(), Duration::from_millis(500))).unwrap();
            let (service, reaches, plugins) = served_route(&store, "a");
            assert!(service.is_none() && !reaches, "{plugins:?}");
            assert_eq!(plugins, ["fault-injection"]);
            assert!(served_route(&store, "b").1);
        }

        #[test]
        fn a_plans_cache_with_bound_routes_in_config_is_split_before_it_is_served() {
            let pki = Pki::new(None);
            let path = pki.path("cache.json");
            let config: serde_json::Value =
                serde_json::from_slice(&bound_leased(7, 3).config).unwrap();
            let cached = serde_json::json!({"revision": 7, "environment": "prod",
                "config": config, "access_generation": 3});
            std::fs::write(&path, cached.to_string()).unwrap();
            let store =
                start_dp(announcing(&pki, &closed_port(), Duration::from_millis(500))).unwrap();
            assert_eq!(served_route(&store, "a").0.as_deref(), Some("svc"));
            assert_earlier_reads_stubs(&std::fs::read_to_string(&path).unwrap());
        }

        #[test]
        fn a_stub_sent_as_is_stays_a_stub_and_a_mismatched_saved_route_is_refused() {
            let config = serde_json::json!({"services": [{"id": "svc", "hosts": ["h"]}],
                "routes": [{"id": "a", "uri": "/orders", "service_id": "svc",
                    "plan_binding": {"api_id": API}}]});
            let cache_of = |config: &str| Cached {
                revision: 1,
                environment: "prod".into(),
                config: RawValue::from_string(config.to_owned()).unwrap(),
                unavailable_managers: BTreeSet::new(),
                bound_consumers: Vec::new(),
                plan_state: None,
                access_generation: 0,
                lease: None,
            };
            let mut cached = cache_of(&config.to_string());
            assert!(cached.separate_plans().unwrap());
            let stubbed = cached.config.get().to_string();
            // A stub is not moved again.
            let mut again = cache_of(&stubbed);
            assert!(!again.separate_plans().unwrap());
            assert!(again.plan_state.is_none());
            // A saved route whose place holds another route is not served.
            let mut v: serde_json::Value = serde_json::from_str(&stubbed).unwrap();
            v["routes"][0]["id"] = serde_json::json!("other");
            cached.config = RawValue::from_string(v.to_string()).unwrap();
            assert!(cached.joined().is_err());
        }

        fn review_cache(pki: &Pki) -> serde_json::Value {
            serde_json::from_slice(&std::fs::read(pki.path("cache.json")).unwrap()).unwrap()
        }

        #[test]
        fn review_recovery_gets_a_new_ack_for_the_same_pair() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(variant(7, 3, false)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let call = cp.next_call();
            cp.next_report();
            assert!(grant(&store).is_none());
            cp.push(&call, leased(7, 3));
            wait_for("fresh lease", || grant(&store).is_some());
            let r = quiet(&mut cp, Duration::from_secs(2))
                .expect("no fresh ACK for the recovered snapshot");
            assert_eq!(
                (r.stream, r.serving, r.confirmed_access_generation),
                (call.stream, 7, 3)
            );
        }

        #[test]
        fn review_renewal_needs_an_initial_grant() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(variant(7, 3, false)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let call = cp.next_call();
            cp.next_report();
            send(&cp, &call, renewal(7, 3, now_ms() + 10 * MIN));
            assert!(quiet(&mut cp, Duration::from_millis(400)).is_none());
            assert!(grant(&store).is_none());
        }

        #[test]
        fn review_refused_snapshot_on_reconnect_cannot_renew_previous_stream() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let first = cp.next_call();
            cp.next_report();
            let original = grant(&store);
            let mut bad = leased(8, 4);
            bad.config = b"{".to_vec();
            *cp.current.lock().unwrap() = Some(bad);
            drop(first);
            let second = cp.next_call();
            assert_eq!(cp.next_report().refused, 8);
            send(&cp, &second, renewal(7, 3, now_ms() + 10 * MIN));
            assert!(quiet(&mut cp, Duration::from_millis(400)).is_none());
            assert_eq!(grant(&store), original);
        }

        #[test]
        fn review_wrong_environment_name_cannot_renew() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let call = cp.next_call();
            cp.next_report();
            let original = grant(&store);
            let mut r = renewal(7, 3, now_ms() + 10 * MIN);
            r.environment = "other".into();
            send(&cp, &call, r);
            assert!(quiet(&mut cp, Duration::from_millis(400)).is_none());
            assert_eq!(grant(&store), original);
        }

        #[test]
        fn review_environment_uuid_cannot_change_with_a_slug() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let call = cp.next_call();
            cp.next_report();
            let mut moved = leased(8, 4);
            moved.environment = "other".into();
            moved.lease.as_mut().unwrap().environment_id =
                "00000000-0000-4000-8000-00000000e002".into();
            cp.push(&call, moved);
            let report = cp.next_report();
            assert_ne!(report.confirmed_access_generation, 4);
            assert!(!grant(&store).is_some_and(|g| g.access_generation == 4));
        }

        #[test]
        fn review_bad_plan_set_leaves_no_live_or_cached_grant() {
            let pki = Pki::new(None);
            let mut bad = variant(7, 3, true);
            bad.lease = leased(7, 3).lease;
            let mut cp = Server::start(&pki, Some(bad));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            assert_eq!(cp.next_report().confirmed_access_generation, 0);
            assert!(review_cache(&pki).get("lease").is_none());
            assert!(grant(&store).is_none());
        }

        #[test]
        fn review_renewal_cannot_extend_different_cached_bytes() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let call = cp.next_call();
            cp.next_report();
            let mut other = review_cache(&pki);
            other["config"]["routes"][0]["id"] = serde_json::json!("different");
            std::fs::write(pki.path("cache.json"), other.to_string()).unwrap();
            let until = now_ms() + 10 * MIN;
            send(&cp, &call, renewal(7, 3, until));
            wait_for("the live renewal", || {
                grant(&store).is_some_and(|g| g.not_after_unix_ms == until)
            });
            assert_ne!(review_cache(&pki)["lease"]["not_after_unix_ms"], until);
        }

        #[test]
        fn review_a_failed_composition_never_persists_a_grant() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let mut cfg = announcing(&pki, &cp.addr, Duration::from_millis(900));
            cfg.cache_start = CacheStart::Refuse;
            let result = provider::start(
                Source::ControlPlane(cfg),
                Some(pki.path("absent-dir")),
                vec![],
                Duration::from_millis(100),
            );
            assert!(result.is_err());
            assert_eq!(cp.next_report().refused, 7);
            if pki.path("cache.json").exists() {
                assert!(review_cache(&pki).get("lease").is_none());
            }
        }

        #[test]
        fn review_offline_cache_must_match_the_node_and_original_bytes() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let _store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let _call = cp.next_call();
            cp.next_report();
            let other = Pki::new(None);
            std::fs::copy(pki.path("cache.json"), other.path("cache.json")).unwrap();
            let mut cache = review_cache(&pki);
            cache["config"]["routes"][0]["id"] = serde_json::json!("new");
            std::fs::write(pki.path("cache.json"), cache.to_string()).unwrap();
            for node in [&other, &pki] {
                let offline =
                    start_dp(announcing(node, &closed_port(), Duration::from_millis(500))).unwrap();
                assert!(!offline.load().access.admits_now());
            }
        }

        #[cfg(target_os = "linux")]
        #[test]
        fn a_valid_binding_of_another_boot_cannot_authorize_offline() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let running = announcing(&pki, &cp.addr, Duration::from_secs(10));
            let node = cache_node(&running).unwrap();
            let store = start_dp(running).unwrap();
            cp.next_report();
            assert!(store.load().access.admits_now());
            let mut cached: Cached =
                serde_json::from_slice(&std::fs::read(pki.path("cache.json")).unwrap()).unwrap();
            let mut saved = cached.lease.take().unwrap();
            saved.boot_id = "00000000-0000-4000-8000-000000000099".into();
            saved.binding = cached.binding(&saved, &node);
            assert!(saved.binding.is_some());
            cached.lease = Some(saved);
            std::fs::write(pki.path("cache.json"), serde_json::to_vec(&cached).unwrap()).unwrap();
            let down = announcing(&pki, &closed_port(), Duration::from_millis(500));
            let offline = start_dp(down).unwrap();
            assert_eq!(served(&offline), ["a"]);
            assert!(grant(&offline).is_none());
        }

        #[test]
        fn review_a_lease_needs_a_valid_uuid_and_a_named_stream() {
            for id in [
                "",
                "invalid",
                "00000000-0000-0000-0000-000000000000",
                ENV_ID,
            ] {
                let pki = Pki::new(None);
                let mut s = leased(7, 3);
                s.lease.as_mut().unwrap().environment_id = id.into();
                let mut cp = Server::start(&pki, Some(s));
                if id == ENV_ID {
                    cp.stamp_streams(false);
                }
                let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
                cp.next_report();
                assert!(grant(&store).is_none());
            }
        }

        // A restored CP can reuse the same counters with a new stream.
        // Do not confirm an earlier snapshot on a refresh of local inputs.
        fn replace_watch(cp: &mut Server, old: Call, next: ConfigSnapshot) -> Call {
            *cp.current.lock().unwrap() = Some(next);
            cp.rt
                .block_on(
                    old.tx
                        .send(Err(Status::unavailable("configuration identity changed"))),
                )
                .unwrap();
            let new = cp.next_call();
            assert_ne!(new.stream, old.stream);
            new
        }

        fn check_refusal_survives_refresh(rejected: ConfigSnapshot) {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let first = cp.next_call();
            assert_eq!(cp.next_report().confirmed_access_generation, 3);
            let original = grant(&store);
            let second = replace_watch(&mut cp, first, rejected);
            let report = cp.next_report();
            assert_eq!(report.stream, second.stream);
            assert_eq!(
                (
                    report.serving,
                    report.refused,
                    report.confirmed_access_generation
                ),
                (7, 7, 0)
            );
            assert!(!report.error.is_empty());
            // The follower refreshes every 100 ms. It can still recompose
            // the old snapshot, which is not a delivery on the second Watch.
            if let Some(r) = quiet(&mut cp, Duration::from_millis(550)) {
                assert_eq!(r.stream, second.stream);
                assert_eq!(
                    (r.serving, r.refused, r.confirmed_access_generation),
                    (7, 7, 0),
                    "refresh replaced the refusal on {}: error={:?}, errors={:?}",
                    r.stream,
                    r.error,
                    r.errors
                );
            }
            assert_eq!(grant(&store), original);
            assert_eq!(served(&store), ["a"]);

            // A real application can clear the refusal.
            let third = replace_watch(&mut cp, second, leased(7, 3));
            let ok = cp.next_report();
            assert_eq!(ok.stream, third.stream);
            assert_eq!(
                (ok.serving, ok.refused, ok.confirmed_access_generation),
                (7, 0, 3)
            );
            assert!(ok.error.is_empty());
        }

        #[test]
        fn review_watch_refused_uuid_cannot_be_confirmed_by_a_refresh() {
            let mut rejected = leased(7, 3);
            rejected.lease.as_mut().unwrap().environment_id =
                "00000000-0000-4000-8000-00000000e002".into();
            check_refusal_survives_refresh(rejected);
        }

        #[test]
        fn review_watch_refused_config_cannot_be_confirmed_by_a_refresh() {
            let mut rejected = leased(7, 3);
            let mut config: serde_json::Value = serde_json::from_slice(&rejected.config).unwrap();
            config["routes"][0]["plugins"] = serde_json::json!(123);
            rejected.config = serde_json::to_vec(&config).unwrap();
            check_refusal_survives_refresh(rejected);
        }

        #[test]
        fn review_watch_recovery_can_apply_a_lower_revision_after_a_refusal() {
            let pki = Pki::new(None);
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = start_dp(announcing(&pki, &cp.addr, Duration::from_secs(10))).unwrap();
            let first = cp.next_call();
            assert_eq!(cp.next_report().confirmed_access_generation, 3);
            let mut bad = leased(8, 4);
            bad.config = b"{".to_vec();
            cp.push(&first, bad);
            assert_eq!(cp.next_report().refused, 8);

            let second = replace_watch(&mut cp, first, leased(6, 2));
            let r = cp.next_report();
            assert_eq!(r.stream, second.stream);
            assert_eq!(
                (r.serving, r.refused, r.confirmed_access_generation),
                (6, 0, 2)
            );
            assert!(r.error.is_empty() && r.errors.is_empty());
            let until = now_ms() + 10 * MIN;
            send(&cp, &second, renewal(6, 2, until));
            wait_for("renewal on the recovered stream", || {
                grant(&store).is_some_and(|g| g.not_after_unix_ms == until)
            });
        }

        #[test]
        fn review_watch_a_failed_composition_can_be_retried_on_refresh() {
            let pki = Pki::new(None);
            let dir = pki.path("certs");
            std::fs::create_dir(&dir).unwrap();
            let mut cp = Server::start(&pki, Some(leased(7, 3)));
            let store = provider::start(
                Source::ControlPlane(announcing(&pki, &cp.addr, Duration::from_secs(10))),
                Some(dir.clone()),
                vec![],
                Duration::from_millis(100),
            )
            .unwrap();
            let first = cp.next_call();
            cp.next_report();
            std::fs::remove_dir(&dir).unwrap();
            cp.push(&first, leased(8, 4));
            assert_eq!(cp.next_report().refused, 8);
            std::fs::create_dir(&dir).unwrap();
            let r = cp.next_report();
            // Served again, but the lease went with the failed build.
            assert_eq!(
                (r.serving, r.refused, r.confirmed_access_generation),
                (8, 0, 0)
            );
            assert!(r.error.is_empty() && r.errors.is_empty());
            assert!(grant(&store).is_none());
            // Asked again on a new Watch: taken and confirmed.
            cp.next_call();
            let r = cp.next_report();
            assert_eq!((r.serving, r.confirmed_access_generation), (8, 4));
            wait_for("the lease of revision 8", || {
                grant(&store).is_some_and(|g| g.config_revision == 8)
            });
        }
    }
}
