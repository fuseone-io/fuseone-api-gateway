//! Upstream selection: weighted round robin over the upstream nodes.

use crate::config::{Node, Upstream};
use std::sync::atomic::{AtomicUsize, Ordering};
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
    /// Verify the upstream certificate and host name.
    pub verify: bool,
    pub pass_host: PassHost,
    pub timeouts: Timeouts,
}

impl Balancer {
    pub fn new(up: &Upstream) -> Result<Self, String> {
        let nodes: Vec<&Node> = up.nodes.iter().filter(|n| n.weight > 0).collect();
        if nodes.is_empty() {
            return Err("upstream has no nodes with weight > 0".into());
        }
        if let Some(t) = up.lb_type.as_deref() {
            if t != "roundrobin" {
                return Err(format!("upstream type {t} is not supported yet"));
            }
        }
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
        let tls = match up.scheme.as_deref().unwrap_or("http") {
            "http" => false,
            "https" => true,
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
        Ok(Balancer {
            ring,
            next: AtomicUsize::new(0),
            tls,
            verify: up.tls.as_ref().and_then(|t| t.verify).unwrap_or(true),
            pass_host,
            timeouts,
        })
    }

    pub fn pick(&self) -> &Node {
        let i = self.next.fetch_add(1, Ordering::Relaxed);
        &self.ring[i % self.ring.len()]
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
            if b.pick().host == "a" {
                a += 1;
            }
        }
        assert_eq!(a, 200);
    }

    #[test]
    fn interleaves_nodes() {
        let b = Balancer::new(&upstream(json!({"nodes": {"a:1": 2, "b:1": 2}}))).unwrap();
        let picks: Vec<String> = (0..4).map(|_| b.pick().host.clone()).collect();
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
    fn rejects_unsupported_settings() {
        assert!(Balancer::new(&upstream(json!({"nodes": {}}))).is_err());
        assert!(Balancer::new(&upstream(json!({"type": "chash", "nodes": {"a:1": 1}}))).is_err());
        assert!(Balancer::new(&upstream(json!({"scheme": "grpc", "nodes": {"a:1": 1}}))).is_err());
    }
}
