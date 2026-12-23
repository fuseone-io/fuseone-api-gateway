// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Upstream name resolution with a TTL cache.
//!
//! `HttpPeer::new` resolves names with blocking `getaddrinfo`, which would stall
//! a runtime thread on every request. Nodes are resolved here instead, off the
//! hot path: IP literals never touch DNS, names are cached for `ttl`, and a stale
//! entry keeps serving if a refresh fails.

use std::collections::HashMap;
use std::future::Future;
use std::io;
use std::net::SocketAddr;
use std::pin::Pin;
use std::sync::RwLock;
use std::time::{Duration, Instant};

type LookupFuture = Pin<Box<dyn Future<Output = io::Result<Vec<SocketAddr>>> + Send>>;
type LookupFn = Box<dyn Fn(String, u16) -> LookupFuture + Send + Sync>;

pub struct DnsCache {
    ttl: Duration,
    lookup: LookupFn,
    entries: RwLock<HashMap<(String, u16), (SocketAddr, Instant)>>,
}

impl DnsCache {
    /// Cache backed by the system resolver (`tokio::net::lookup_host`).
    pub fn new(ttl: Duration) -> Self {
        Self::with_lookup(
            ttl,
            Box::new(|host, port| {
                Box::pin(async move {
                    Ok(tokio::net::lookup_host((host.as_str(), port))
                        .await?
                        .collect())
                })
            }),
        )
    }

    pub fn with_lookup(ttl: Duration, lookup: LookupFn) -> Self {
        Self {
            ttl,
            lookup,
            entries: RwLock::new(HashMap::new()),
        }
    }

    pub async fn resolve(&self, host: &str, port: u16) -> io::Result<SocketAddr> {
        if let Ok(ip) = host.parse() {
            return Ok(SocketAddr::new(ip, port));
        }
        let key = (host.to_string(), port);
        let cached = self.entries.read().unwrap().get(&key).copied();
        if let Some((addr, at)) = cached {
            if at.elapsed() < self.ttl {
                return Ok(addr);
            }
        }
        let fresh = (self.lookup)(key.0.clone(), port).await.and_then(|addrs| {
            // Prefer IPv4, as container and cluster networks usually do.
            addrs
                .iter()
                .find(|a| a.is_ipv4())
                .or(addrs.first())
                .copied()
                .ok_or_else(|| io::Error::new(io::ErrorKind::NotFound, "no addresses"))
        });
        match (fresh, cached) {
            (Ok(addr), _) => {
                self.entries
                    .write()
                    .unwrap()
                    .insert(key, (addr, Instant::now()));
                Ok(addr)
            }
            (Err(e), Some((stale, _))) => {
                log::warn!("dns refresh for {host} failed, serving stale {stale}: {e}");
                Ok(stale)
            }
            (Err(e), None) => Err(e),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::Arc;

    fn counting(fail: Arc<std::sync::atomic::AtomicBool>) -> (Arc<AtomicUsize>, LookupFn) {
        let calls = Arc::new(AtomicUsize::new(0));
        let c = calls.clone();
        let f: LookupFn = Box::new(move |_host, port| {
            c.fetch_add(1, Ordering::SeqCst);
            let fail = fail.load(Ordering::SeqCst);
            Box::pin(async move {
                if fail {
                    Err(io::Error::other("dns down"))
                } else {
                    Ok(vec![SocketAddr::from(([10, 0, 0, 7], port))])
                }
            })
        });
        (calls, f)
    }

    #[tokio::test]
    async fn ip_literals_skip_dns() {
        let (calls, f) = counting(Default::default());
        let dns = DnsCache::with_lookup(Duration::from_secs(5), f);
        assert_eq!(
            dns.resolve("127.0.0.1", 8080).await.unwrap(),
            "127.0.0.1:8080".parse().unwrap()
        );
        assert_eq!(
            dns.resolve("::1", 80).await.unwrap(),
            "[::1]:80".parse().unwrap()
        );
        assert_eq!(calls.load(Ordering::SeqCst), 0);
    }

    #[tokio::test]
    async fn names_are_cached_within_ttl() {
        let (calls, f) = counting(Default::default());
        let dns = DnsCache::with_lookup(Duration::from_secs(60), f);
        for _ in 0..5 {
            assert_eq!(
                dns.resolve("upstream", 80).await.unwrap(),
                "10.0.0.7:80".parse().unwrap()
            );
        }
        assert_eq!(calls.load(Ordering::SeqCst), 1);
        dns.resolve("upstream", 81).await.unwrap();
        assert_eq!(calls.load(Ordering::SeqCst), 2, "port is part of the key");
    }

    #[tokio::test]
    async fn expired_entries_are_refreshed() {
        let (calls, f) = counting(Default::default());
        let dns = DnsCache::with_lookup(Duration::ZERO, f);
        dns.resolve("upstream", 80).await.unwrap();
        dns.resolve("upstream", 80).await.unwrap();
        assert_eq!(calls.load(Ordering::SeqCst), 2);
    }

    #[tokio::test]
    async fn stale_entry_survives_failed_refresh() {
        let fail = Arc::new(std::sync::atomic::AtomicBool::new(false));
        let (_calls, f) = counting(fail.clone());
        let dns = DnsCache::with_lookup(Duration::ZERO, f);
        dns.resolve("upstream", 80).await.unwrap();
        fail.store(true, Ordering::SeqCst);
        assert_eq!(
            dns.resolve("upstream", 80).await.unwrap(),
            "10.0.0.7:80".parse().unwrap()
        );
        assert!(
            dns.resolve("other", 80).await.is_err(),
            "no stale entry to fall back on"
        );
    }

    #[tokio::test]
    async fn real_lookup_resolves_localhost() {
        let dns = DnsCache::new(Duration::from_secs(5));
        let addr = dns.resolve("localhost", 9).await.unwrap();
        assert!(addr.ip().is_loopback());
        assert_eq!(addr.port(), 9);
    }
}
