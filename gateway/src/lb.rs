// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Upstream selection over the upstream nodes that are healthy (all of them
//! when none is): weighted round robin, or consistent hashing on a key
//! (`chash`, see [`chash`]); retries on other nodes.

mod chash;

use crate::config::{Node, Upstream};
use crate::health::{Checker, TargetSpec};
use crate::plugins::{PluginCtx, RequestInfo};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

#[derive(Debug, Clone, PartialEq)]
pub enum PassHost {
    /// Keep the client's Host header (APISIX default).
    Pass,
    /// Use the selected node's host.
    Node,
    /// Use a fixed host.
    Rewrite(String),
}

#[derive(Debug, Clone, Copy, PartialEq, Default)]
pub struct Timeouts {
    pub connect: Option<Duration>,
    pub send: Option<Duration>,
    pub read: Option<Duration>,
}

#[derive(Debug)]
pub struct Balancer {
    /// Nodes repeated by weight (weights divided by their gcd).
    ring: Vec<Node>,
    next: AtomicUsize,
    pub tls: bool,
    /// `grpc` or `grpcs`: HTTP/2 to the nodes, with or without TLS.
    pub grpc: bool,
    /// Verify the upstream certificate and host name.
    pub verify: bool,
    pub pass_host: PassHost,
    pub timeouts: Timeouts,
    /// Further nodes tried when connecting fails.
    pub retries: usize,
    pub retry_timeout: Option<Duration>,
    pub checker: Option<Arc<Checker>>,
    /// What the checker probes, node by node.
    pub targets: Vec<TargetSpec>,
    /// Nodes in the ring.
    distinct: usize,
    /// `type: chash`.
    hash: Option<Hash>,
}

/// What a `chash` upstream hashes, and its rings.
#[derive(Debug)]
struct Hash {
    on: HashOn,
    /// Every node's ring.
    all: Arc<chash::Ring>,
    /// The ring of the healthy nodes, for the health it was made for.
    healthy: Mutex<Option<(Vec<bool>, Arc<chash::Ring>)>>,
}

/// APISIX's `hash_on`.
#[derive(Debug)]
enum HashOn {
    /// A variable: `vars` (the key), `header` (`http_<key>`), `cookie`
    /// (`cookie_<key>`).
    Var(String),
    Consumer,
    /// `vars_combinations`: a `$var` template.
    Template(crate::vars::Template),
}

impl Balancer {
    /// A balancer whose health state is kept under the upstream's id, or
    /// under its settings when it has none.
    pub fn new(up: &Upstream) -> Result<Self, String> {
        Self::owned(up, &Self::default_owner(up))
    }

    /// [`Balancer::new`] for a stream route ([`Balancer::stream`]).
    pub fn new_stream(up: &Upstream) -> Result<Self, String> {
        Self::stream(up, &Self::default_owner(up))
    }

    fn default_owner(up: &Upstream) -> String {
        match &up.id {
            Some(id) => format!("upstreams/{id}"),
            // An inline upstream (traffic-split's) is told by its checks and
            // nodes, as a digest: the checks may carry credentials (probe
            // headers), and the name is reported to the control plane.
            None => {
                let identity = format!(
                    "{}|{}",
                    serde_json::to_string(&up.checks).unwrap_or_default(),
                    up.nodes
                        .iter()
                        .map(|n| format!("{}:{}", n.host, n.port))
                        .collect::<Vec<_>>()
                        .join(",")
                );
                let digest = openssl::sha::sha256(identity.as_bytes());
                let hex: String = digest[..8].iter().map(|b| format!("{b:02x}")).collect();
                format!("upstream:{hex}")
            }
        }
    }

    /// A balancer whose health state is kept under `owner` (`routes/1`...).
    pub fn owned(up: &Upstream, owner: &str) -> Result<Self, String> {
        Self::build(up, owner, false)
    }

    /// A balancer for a stream route: `tls` connects with TLS, any other
    /// scheme plainly, over the protocol of the listener (TCP or UDP), as
    /// nginx's `proxy_pass` in a stream server.
    pub fn stream(up: &Upstream, owner: &str) -> Result<Self, String> {
        Self::build(up, owner, true)
    }

    fn build(up: &Upstream, owner: &str, stream: bool) -> Result<Self, String> {
        let nodes: Vec<&Node> = up.nodes.iter().filter(|n| n.weight > 0).collect();
        if nodes.is_empty() {
            return Err("upstream has no nodes with weight > 0".into());
        }
        let hash = match up.lb_type.as_deref().unwrap_or("roundrobin") {
            "roundrobin" => None,
            "chash" => {
                let key = up.key.as_deref().filter(|k| !k.is_empty());
                let key = key.ok_or("upstream type chash needs a key")?;
                let on = match up.hash_on.as_deref().unwrap_or("vars") {
                    "vars" => HashOn::Var(key.to_string()),
                    "header" => HashOn::Var(format!("http_{key}")),
                    "cookie" => HashOn::Var(format!("cookie_{key}")),
                    "consumer" => HashOn::Consumer,
                    "vars_combinations" => HashOn::Template(crate::vars::Template::parse(key)),
                    other => return Err(format!("invalid hash_on {other}")),
                };
                let ring = chash::Ring::new(nodes.iter().map(|n| (*n).clone()).collect());
                Some(Hash {
                    on,
                    all: Arc::new(ring),
                    healthy: Mutex::new(None),
                })
            }
            t => return Err(format!("upstream type {t} is not supported yet")),
        };
        let g = nodes.iter().fold(0, |acc, n| gcd(acc, n.weight));
        // Interleave by weight so that a heavy node is not hit in long bursts.
        let mut ring = Vec::new();
        let max = nodes.iter().map(|n| n.weight / g).max().unwrap_or(1);
        for round in 0..max {
            for n in &nodes {
                if round < n.weight / g {
                    ring.push((*n).clone());
                }
            }
        }
        let (tls, grpc) = match up.scheme.as_deref().unwrap_or("http") {
            "tls" if stream => (true, false),
            _ if stream => (false, false),
            s @ ("tcp" | "tls" | "udp") => {
                return Err(format!("upstream scheme {s} is for stream routes"))
            }
            "http" => (false, false),
            "https" => (true, false),
            "grpc" => (false, true),
            "grpcs" => (true, true),
            other => return Err(format!("upstream scheme {other} is not supported yet")),
        };
        let pass_host = match up.pass_host.as_deref().unwrap_or("pass") {
            "pass" => PassHost::Pass,
            "node" => PassHost::Node,
            "rewrite" => PassHost::Rewrite(
                up.upstream_host
                    .clone()
                    .ok_or("pass_host rewrite needs upstream_host")?,
            ),
            other => return Err(format!("invalid pass_host {other}")),
        };
        let secs = |s: f64| (s > 0.0).then(|| Duration::from_secs_f64(s));
        let timeouts = up
            .timeout
            .map(|t| Timeouts {
                connect: secs(t.connect),
                send: secs(t.send),
                read: secs(t.read),
            })
            .unwrap_or_default();
        let retries = match up.retries {
            Some(n) if n >= 0 => n as usize,
            _ => up.nodes.len().saturating_sub(1),
        };
        let retry_timeout = up
            .retry_timeout
            .filter(|t| *t > 0.0)
            .map(Duration::from_secs_f64);
        let (checker, targets) = match &up.checks {
            None => (None, Vec::new()),
            Some(conf) => {
                let checks = crate::health::Checks::parse(conf)?;
                let rewrite = match &pass_host {
                    PassHost::Rewrite(h) => Some(h.clone()),
                    _ => None,
                };
                let targets: Vec<TargetSpec> = up
                    .nodes
                    .iter()
                    .map(|n| TargetSpec {
                        host: n.host.clone(),
                        port: checks.active.port.unwrap_or(n.port),
                        // a name node is probed by its name, an address by
                        // active.host or itself
                        host_header: rewrite.clone().or_else(|| {
                            n.host
                                .parse::<std::net::IpAddr>()
                                .is_err()
                                .then(|| n.host.clone())
                        }),
                    })
                    .collect();
                let checker = crate::health::checker(owner, conf, targets.clone())?;
                (Some(checker), targets)
            }
        };
        Ok(Balancer {
            distinct: nodes.len(),
            ring,
            next: AtomicUsize::new(0),
            tls,
            grpc,
            verify: up.tls.as_ref().and_then(|t| t.verify).unwrap_or(true),
            pass_host,
            timeouts,
            retries,
            retry_timeout,
            checker,
            targets,
            hash,
        })
    }

    /// The key a `chash` upstream hashes for this request or connection,
    /// as APISIX's `fetch_chash_hash_key`: the client's address when the
    /// key has no value. `None` for other upstreams.
    pub fn hash_key(&self, req: &RequestInfo, ctx: &PluginCtx) -> Option<String> {
        let hash = self.hash.as_ref()?;
        let key = match &hash.on {
            HashOn::Var(name) => crate::vars::get(name, req, ctx).map(|v| v.into_owned()),
            HashOn::Consumer => ctx.consumer_name().map(str::to_string),
            HashOn::Template(t) => {
                let (s, resolved) = t.resolve_req(req, ctx);
                (resolved > 0).then_some(s)
            }
        };
        Some(key.unwrap_or_else(|| ctx.client_ip(req).to_string()))
    }

    /// The node for `key` (see [`hash_key`](Self::hash_key)) not in
    /// `tried`: by the ring of the healthy nodes on a `chash` upstream,
    /// else as [`pick`](Self::pick).
    pub fn pick_keyed(&self, key: Option<&str>, tried: &[Node]) -> Option<Node> {
        let (Some(hash), Some(key)) = (&self.hash, key) else {
            return self.pick(tried);
        };
        let ring = self.healthy_ring(hash);
        let node = ring.walk(key).find(|n| !tried.contains(n)).cloned();
        node
    }

    /// The ring of the healthy nodes, all of them when every node or none
    /// is, as APISIX rebuilds its picker over the healthy ones.
    fn healthy_ring(&self, hash: &Hash) -> Arc<chash::Ring> {
        if self.checker.is_none() {
            return hash.all.clone();
        }
        let up: Vec<bool> = hash.all.nodes.iter().map(|n| self.healthy(n)).collect();
        if up.iter().all(|u| *u) || !up.iter().any(|u| *u) {
            return hash.all.clone();
        }
        let mut cached = self.lock_healthy(hash);
        if let Some((mask, ring)) = cached.as_ref() {
            if *mask == up {
                return ring.clone();
            }
        }
        let nodes = hash
            .all
            .nodes
            .iter()
            .zip(&up)
            .filter(|(_, u)| **u)
            .map(|(n, _)| n.clone())
            .collect();
        let ring = Arc::new(chash::Ring::new(nodes));
        *cached = Some((up, ring.clone()));
        ring
    }

    fn lock_healthy<'a>(
        &self,
        hash: &'a Hash,
    ) -> std::sync::MutexGuard<'a, Option<(Vec<bool>, Arc<chash::Ring>)>> {
        hash.healthy.lock().unwrap_or_else(|p| p.into_inner())
    }

    /// Nodes that can be picked.
    pub fn node_count(&self) -> usize {
        self.distinct
    }

    /// The port the checks probe for `node`.
    fn checked_port(&self, node: &Node) -> u16 {
        self.checker
            .as_ref()
            .and_then(|c| c.checks().active.port)
            .unwrap_or(node.port)
    }

    /// Whether `node` takes traffic by the health checks.
    pub fn healthy(&self, node: &Node) -> bool {
        self.checker
            .as_ref()
            .is_none_or(|c| c.healthy(&node.host, self.checked_port(node)))
    }

    /// The next node not in `tried`: a healthy one when there is any.
    /// `None` when every node was tried.
    pub fn pick(&self, tried: &[Node]) -> Option<Node> {
        let start = self.next.fetch_add(1, Ordering::Relaxed);
        let len = self.ring.len();
        let any_healthy = self.checker.is_none() || self.ring.iter().any(|n| self.healthy(n));
        (0..len)
            .map(|k| &self.ring[(start + k) % len])
            .find(|n| !tried.contains(n) && (!any_healthy || self.healthy(n)))
            .cloned()
    }

    /// Counts what happened to a request on `node` (passive checks).
    pub fn report(&self, node: &Node, outcome: crate::health::Outcome) {
        if let Some(c) = &self.checker {
            c.report(&node.host, self.checked_port(node), outcome, false);
        }
    }

    /// Whether final statuses are reported (`checks.passive` configured).
    pub fn passive(&self) -> bool {
        self.checker
            .as_ref()
            .is_some_and(|c| c.checks().passive_configured)
    }
}

fn gcd(a: u32, b: u32) -> u32 {
    if b == 0 {
        a
    } else {
        gcd(b, a % b)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::health::Outcome;

    #[test]
    fn upstream_tls_verification_is_on_unless_disabled() {
        let up = |extra: serde_json::Value| {
            let mut v = serde_json::json!({"scheme": "https", "nodes": {"a:443": 1}});
            v.as_object_mut()
                .unwrap()
                .extend(extra.as_object().unwrap().clone());
            Balancer::new(&serde_json::from_value(v).unwrap()).unwrap()
        };
        assert!(up(serde_json::json!({})).verify, "verified by default");
        assert!(up(serde_json::json!({"tls": {"verify": true}})).verify);
        assert!(!up(serde_json::json!({"tls": {"verify": false}})).verify);
    }
    use crate::config::Snapshot;
    use serde_json::json;

    fn upstream(v: serde_json::Value) -> Upstream {
        Snapshot::from_json(&json!({"upstreams": [v]}).to_string())
            .unwrap()
            .upstreams
            .remove(0)
    }

    #[test]
    fn distributes_by_weight() {
        let b = Balancer::new(&upstream(json!({"nodes": {"a:1": 20, "b:1": 10}}))).unwrap();
        let mut a = 0;
        for _ in 0..300 {
            if b.pick(&[]).unwrap().host == "a" {
                a += 1;
            }
        }
        assert_eq!(a, 200);
    }

    #[test]
    fn interleaves_nodes() {
        let b = Balancer::new(&upstream(json!({"nodes": {"a:1": 2, "b:1": 2}}))).unwrap();
        let picks: Vec<String> = (0..4).map(|_| b.pick(&[]).unwrap().host).collect();
        assert_eq!(picks, vec!["a", "b", "a", "b"]);
    }

    #[test]
    fn reads_scheme_pass_host_and_timeouts() {
        let b = Balancer::new(&upstream(json!({
            "nodes": {"svc:443": 1}, "scheme": "https", "pass_host": "rewrite",
            "upstream_host": "internal", "timeout": {"connect": 0.5, "send": 2, "read": 3}
        })))
        .unwrap();
        assert!(b.tls);
        assert_eq!(b.pass_host, PassHost::Rewrite("internal".into()));
        assert_eq!(b.timeouts.connect, Some(Duration::from_millis(500)));
    }

    #[test]
    fn an_inline_upstreams_checker_is_named_without_its_checks() {
        let up = upstream(json!({"nodes": {"10.7.0.1:80": 1},
            "checks": {"active": {"req_headers": ["Authorization: Bearer s3cr3t-token"],
                "healthy": {"interval": 3600}, "unhealthy": {"interval": 3600}}}}));
        let b = Balancer::new(&up).unwrap();
        let owners: Vec<String> = crate::health::states()
            .into_iter()
            .map(|s| s.owner)
            .filter(|o| o.starts_with("upstream:"))
            .collect();
        assert!(!owners.is_empty());
        assert!(
            owners
                .iter()
                .all(|o| !o.contains("s3cr3t") && !o.contains("Authorization")),
            "{owners:?}"
        );
        // the same upstream keeps its checker, another gets its own
        assert_eq!(Balancer::default_owner(&up), Balancer::default_owner(&up));
        let other = upstream(json!({"nodes": {"10.7.0.2:80": 1}, "checks": {"active": {}}}));
        assert_ne!(
            Balancer::default_owner(&up),
            Balancer::default_owner(&other)
        );
        drop(b);
    }

    fn checked(v: serde_json::Value, owner: &str) -> Balancer {
        Balancer::owned(&upstream(v), owner).unwrap()
    }

    #[test]
    fn unhealthy_nodes_are_skipped_until_all_are() {
        let b = checked(
            json!({"nodes": {"a:1": 1, "b:1": 1},
                "checks": {"active": {"unhealthy": {"http_failures": 1}}}}),
            "test/lb-skip",
        );
        let c = b.checker.clone().unwrap();
        c.report("b", 1, Outcome::Status(Some(500)), true);
        let picks: Vec<String> = (0..4).map(|_| b.pick(&[]).unwrap().host).collect();
        assert_eq!(picks, vec!["a", "a", "a", "a"]);
        // every node unhealthy: all of them again (APISIX's fail-open)
        c.report("a", 1, Outcome::Status(Some(500)), true);
        let mut picks: Vec<String> = (0..4).map(|_| b.pick(&[]).unwrap().host).collect();
        picks.sort();
        assert_eq!(picks, vec!["a", "a", "b", "b"]);
    }

    #[test]
    fn retries_skip_tried_nodes() {
        let b = Balancer::new(&upstream(json!({"nodes": {"a:1": 1, "b:1": 1, "c:1": 1}}))).unwrap();
        assert_eq!(b.retries, 2, "one less than the nodes by default");
        let first = b.pick(&[]).unwrap();
        let second = b.pick(std::slice::from_ref(&first)).unwrap();
        assert_ne!(first, second);
        let third = b.pick(&[first.clone(), second.clone()]).unwrap();
        assert!(third != first && third != second);
        assert!(b.pick(&[first, second, third]).is_none(), "all tried");
        let b = Balancer::new(&upstream(
            json!({"nodes": {"a:1": 1, "b:1": 1}, "retries": 0,
            "retry_timeout": 1.5}),
        ))
        .unwrap();
        assert_eq!(b.retries, 0);
        assert_eq!(b.retry_timeout, Some(Duration::from_millis(1500)));
        let b = Balancer::new(&upstream(
            json!({"nodes": {"a:1": 1, "b:1": 1}, "retries": -1}),
        ))
        .unwrap();
        assert_eq!(b.retries, 1);
    }

    #[test]
    fn probes_go_to_the_checked_port_with_the_node_name() {
        let b = checked(
            json!({"nodes": {"10.0.0.1:80": 1, "svc.local:8080": 1},
                "checks": {"active": {"port": 9000}}}),
            "test/lb-targets",
        );
        let c = b.checker.as_ref().unwrap();
        assert!(c.health("10.0.0.1", 9000).is_some());
        assert!(c.health("svc.local", 9000).is_some());
        assert_eq!(
            b.targets,
            vec![
                TargetSpec {
                    host: "10.0.0.1".into(),
                    port: 9000,
                    host_header: None
                },
                TargetSpec {
                    host: "svc.local".into(),
                    port: 9000,
                    host_header: Some("svc.local".into())
                },
            ]
        );
        let b = checked(
            json!({"nodes": {"10.0.0.1:80": 1}, "pass_host": "rewrite", "upstream_host": "api.example",
                "checks": {"active": {}}}),
            "test/lb-rewrite",
        );
        assert_eq!(b.targets[0].host_header.as_deref(), Some("api.example"));
        assert!(Balancer::owned(
            &upstream(json!({"nodes": {"a:1": 1}, "checks": {"passive": {}}})),
            "test/bad"
        )
        .is_err());
    }

    #[test]
    fn rejects_unsupported_settings() {
        assert!(Balancer::new(&upstream(json!({"nodes": {}}))).is_err());
        assert!(Balancer::new(&upstream(json!({"type": "chash", "nodes": {"a:1": 1}}))).is_err());
        assert!(Balancer::new(&upstream(
            json!({"type": "least_conn", "nodes": {"a:1": 1}})
        ))
        .is_err());
        assert!(Balancer::new(&upstream(
            json!({"type": "chash", "key": "x", "hash_on": "body", "nodes": {"a:1": 1}})
        ))
        .is_err());
        assert!(Balancer::new(&upstream(json!({"scheme": "ws", "nodes": {"a:1": 1}}))).is_err());
    }

    #[test]
    fn stream_schemes_are_for_stream_routes() {
        let up = |scheme: &str| upstream(json!({"scheme": scheme, "nodes": {"a:1": 1}}));
        for scheme in ["tcp", "tls", "udp"] {
            let e = Balancer::new(&up(scheme)).unwrap_err();
            assert!(e.contains("stream routes"), "{scheme}: {e}");
        }
        let tls = Balancer::stream(&up("tls"), "test/stream-tls").unwrap();
        assert!(tls.tls && !tls.grpc);
        assert!(!Balancer::stream(&up("tcp"), "test/stream-tcp").unwrap().tls);
        // no scheme: plain TCP
        let plain = upstream(json!({"nodes": {"a:1": 1}}));
        assert!(!Balancer::stream(&plain, "test/stream-plain").unwrap().tls);
        // the listener's protocol is the upstream's: udp is plain, as tcp
        assert!(!Balancer::stream(&up("udp"), "test/stream-udp").unwrap().tls);
    }

    #[test]
    fn grpc_schemes_speak_http2() {
        let b = |scheme: &str| {
            Balancer::new(&upstream(json!({"scheme": scheme, "nodes": {"a:1": 1}}))).unwrap()
        };
        assert!(b("grpc").grpc && !b("grpc").tls);
        assert!(b("grpcs").grpc && b("grpcs").tls);
        assert!(!b("http").grpc && !b("https").grpc);
    }

    #[test]
    fn chash_keys_come_from_vars_headers_cookies_and_templates() {
        use crate::plugins::testutil::Req;
        use crate::plugins::PluginCtx;
        let nodes = json!({"10.0.0.1:80": 1, "10.0.0.2:80": 1, "10.0.0.3:80": 1});
        let b = |hash_on: &str, key: &str| {
            Balancer::new(&upstream(
                json!({"type": "chash", "hash_on": hash_on, "key": key, "nodes": nodes}),
            ))
            .unwrap()
        };
        let req = Req::get("/a?user=jo")
            .header("x-user", "ann")
            .header("cookie", "sid=s1")
            .with_ip("192.0.2.7");
        let ctx = PluginCtx::default();
        let key = |b: Balancer| b.hash_key(&req.info(), &ctx);
        assert_eq!(key(b("vars", "arg_user")).as_deref(), Some("jo"));
        assert_eq!(key(b("header", "x-user")).as_deref(), Some("ann"));
        assert_eq!(key(b("cookie", "sid")).as_deref(), Some("s1"));
        assert_eq!(
            key(b("vars_combinations", "$arg_user-$http_x_user")).as_deref(),
            Some("jo-ann")
        );
        // no value, or no consumer: the client's address
        assert_eq!(key(b("header", "x-none")).as_deref(), Some("192.0.2.7"));
        assert_eq!(key(b("consumer", "x")).as_deref(), Some("192.0.2.7"));
        assert_eq!(
            key(b("vars_combinations", "$arg_none$http_none")).as_deref(),
            Some("192.0.2.7")
        );
        // round robin has no key
        let rr = Balancer::new(&upstream(json!({"nodes": nodes}))).unwrap();
        assert_eq!(rr.hash_key(&req.info(), &ctx), None);
    }

    #[test]
    fn chash_sends_a_key_to_one_node_and_retries_along_the_ring() {
        let b = Balancer::new(&upstream(json!({"type": "chash", "key": "remote_addr",
            "nodes": {"10.0.0.1:80": 1, "10.0.0.2:80": 1, "10.0.0.3:80": 1}})))
        .unwrap();
        // the same node every time (resty.chash: client-1 is on 10.0.0.3)
        for _ in 0..5 {
            assert_eq!(
                b.pick_keyed(Some("client-1"), &[]).unwrap().host,
                "10.0.0.3"
            );
        }
        let first = b.pick_keyed(Some("client-1"), &[]).unwrap();
        let second = b
            .pick_keyed(Some("client-1"), std::slice::from_ref(&first))
            .unwrap();
        assert_eq!(second.host, "10.0.0.1");
        let third = b
            .pick_keyed(Some("client-1"), &[first.clone(), second.clone()])
            .unwrap();
        assert_eq!(third.host, "10.0.0.2");
        assert_eq!(
            b.pick_keyed(Some("client-1"), &[first, second, third]),
            None
        );
        // without a key: round robin
        let hosts: std::collections::HashSet<String> = (0..3)
            .map(|_| b.pick_keyed(None, &[]).unwrap().host)
            .collect();
        assert_eq!(hosts.len(), 3);
    }

    #[test]
    fn chash_skips_unhealthy_nodes_with_their_own_ring() {
        use crate::health::Outcome;
        let b = checked(
            json!({"type": "chash", "key": "remote_addr",
                   "nodes": {"10.0.0.1:80": 1, "10.0.0.2:80": 1, "10.0.0.3:80": 1},
                   "checks": {"active": {"unhealthy": {"http_failures": 1}}}}),
            "test/chash-health",
        );
        assert_eq!(
            b.pick_keyed(Some("client-1"), &[]).unwrap().host,
            "10.0.0.3"
        );
        let c = b.checker.clone().unwrap();
        c.report("10.0.0.3", 80, Outcome::Status(Some(500)), true);
        // the ring of 10.0.0.1 and 10.0.0.2, as APISIX's picker over them
        let ring = chash::Ring::new(
            b.ring
                .iter()
                .filter(|n| n.host != "10.0.0.3")
                .cloned()
                .collect(),
        );
        let want = ring.walk("client-1").next().unwrap().host.clone();
        assert_eq!(b.pick_keyed(Some("client-1"), &[]).unwrap().host, want);
    }
}
