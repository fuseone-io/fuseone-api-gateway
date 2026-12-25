// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The client's address behind the proxies in front of the gateway (an
//! ingress, a load balancer, a CDN), taken as each request comes in, before
//! the route is chosen: routes' `remote_addrs` and `vars`, platform flows,
//! the WAF, plugins and logs all see the client, not the last proxy. As
//! nginx's `set_real_ip_from` / `real_ip_header` with `real_ip_recursive`,
//! or Envoy's trusted hops: a setting of the deployment, not of an API.

use crate::ipmatch::IpMatcher;
use http::{HeaderMap, HeaderName};
use std::net::IpAddr;
use std::sync::OnceLock;

/// Set once at startup by `--real-ip-header` and `--trusted-addresses`.
pub static REAL_IP: OnceLock<RealIp> = OnceLock::new();

#[derive(Debug)]
pub struct RealIp {
    header: HeaderName,
    trusted: IpMatcher,
    /// X-Forwarded-For: a list, read right to left past the trusted proxies.
    list: bool,
}

impl RealIp {
    /// `header` names the client's address on requests from `trusted`.
    pub fn new(header: &str, trusted: IpMatcher) -> Result<Self, String> {
        let header = HeaderName::try_from(header.trim())
            .map_err(|_| format!("{header:?} is not a header name"))?;
        let list = header == "x-forwarded-for";
        Ok(RealIp {
            header,
            trusted,
            list,
        })
    }

    pub fn header(&self) -> &HeaderName {
        &self.header
    }

    /// The client of a request that came from `peer`: `None` when `peer` is
    /// not a trusted proxy, or the header does not name a client (missing,
    /// sent twice where one value is expected, not an address).
    ///
    /// X-Forwarded-For (all its headers, in order) is read from the right:
    /// the first address that is not a trusted proxy is the client; one that
    /// cannot be read ends the search there, as what is left of it was
    /// written by someone untrusted; when every address is trusted, the
    /// leftmost.
    pub fn client(&self, peer: &str, headers: &HeaderMap) -> Option<IpAddr> {
        if !self.trusted.matches(peer) {
            return None;
        }
        let mut values = headers.get_all(&self.header).iter();
        if !self.list {
            let only = values.next()?;
            if values.next().is_some() {
                return None;
            }
            return parse_ip(only.to_str().ok()?.trim());
        }
        let mut addrs = Vec::new();
        for v in values {
            addrs.extend(v.to_str().ok()?.split(',').map(str::trim));
        }
        let mut leftmost = None;
        for a in addrs.iter().rev() {
            let ip = parse_ip(a)?;
            if !self.trusted.matches(&ip.to_string()) {
                return Some(ip);
            }
            leftmost = Some(ip);
        }
        leftmost
    }
}

/// `ip`, `ip:port`, `[v6]` or `[v6]:port` to the IP, if valid.
pub fn parse_ip(addr: &str) -> Option<IpAddr> {
    let (host, port) = if addr.starts_with('[') {
        match addr.rfind("]:") {
            _ if addr.ends_with(']') => (addr, None),
            Some(i) => (&addr[..=i], Some(&addr[i + 2..])),
            None => return None,
        }
    } else if addr.matches(':').count() == 1 {
        let (h, p) = addr.split_once(':')?;
        (h, Some(p))
    } else {
        (addr, None)
    };
    // As APISIX: a port that is not a number is ignored, a numeric one checked.
    if let Some(port) = port.and_then(|p| p.parse::<i64>().ok()) {
        if !(1..=65535).contains(&port) {
            return None;
        }
    }
    let host = host
        .strip_prefix('[')
        .and_then(|h| h.strip_suffix(']'))
        .unwrap_or(host);
    host.parse().ok()
}

#[cfg(test)]
mod tests {
    use super::*;

    fn real_ip(header: &str, trusted: &[&str]) -> RealIp {
        let trusted: Vec<String> = trusted.iter().map(|s| s.to_string()).collect();
        RealIp::new(header, IpMatcher::new(&trusted).unwrap()).unwrap()
    }

    fn headers(pairs: &[(&str, &str)]) -> HeaderMap {
        let mut h = HeaderMap::new();
        for (k, v) in pairs {
            h.append(HeaderName::try_from(*k).unwrap(), v.parse().unwrap());
        }
        h
    }

    fn client(r: &RealIp, peer: &str, pairs: &[(&str, &str)]) -> Option<String> {
        r.client(peer, &headers(pairs)).map(|ip| ip.to_string())
    }

    #[test]
    fn x_forwarded_for_is_read_right_to_left_past_trusted_proxies() {
        let r = real_ip("X-Forwarded-For", &["10.0.0.0/8", "172.16.0.1"]);
        let xff = |v: &str| client(&r, "10.0.0.5", &[("x-forwarded-for", v)]);
        // ingress (peer) <- cdn 172.16.0.1 <- client
        assert_eq!(
            xff("203.0.113.7, 172.16.0.1").as_deref(),
            Some("203.0.113.7")
        );
        // what the client wrote itself on the left is not believed
        assert_eq!(
            xff("1.1.1.1, 203.0.113.7, 10.1.2.3").as_deref(),
            Some("203.0.113.7")
        );
        // all trusted: the leftmost
        assert_eq!(xff("10.9.9.9, 172.16.0.1").as_deref(), Some("10.9.9.9"));
        // garbage written by an untrusted hop ends the search
        assert_eq!(xff("203.0.113.7, junk, 10.1.2.3"), None);
        assert_eq!(xff("203.0.113.7, junk").as_deref(), None);
        // ports and brackets, as APISIX's real-ip takes them
        assert_eq!(
            xff("[2001:db8::1]:443, 10.0.0.1").as_deref(),
            Some("2001:db8::1")
        );
        assert_eq!(xff("198.51.100.4:5000").as_deref(), Some("198.51.100.4"));
        // several headers are one list, in order
        assert_eq!(
            client(
                &r,
                "10.0.0.5",
                &[
                    ("x-forwarded-for", "198.51.100.1"),
                    ("x-forwarded-for", "203.0.113.9, 10.0.0.2")
                ]
            )
            .as_deref(),
            Some("203.0.113.9")
        );
        assert_eq!(client(&r, "10.0.0.5", &[]), None);
    }

    #[test]
    fn only_a_trusted_peer_may_name_the_client() {
        let r = real_ip("X-Forwarded-For", &["10.0.0.0/8"]);
        let h = [("x-forwarded-for", "203.0.113.7")];
        assert_eq!(client(&r, "10.0.0.5", &h).as_deref(), Some("203.0.113.7"));
        assert_eq!(client(&r, "198.51.100.1", &h), None);
        assert_eq!(client(&r, "", &h), None);
    }

    #[test]
    fn a_single_value_header_must_be_sent_once() {
        let r = real_ip("CF-Connecting-IP", &["173.245.48.0/20"]);
        let peer = "173.245.48.10";
        assert_eq!(
            client(&r, peer, &[("cf-connecting-ip", " 2001:db8::7 ")]).as_deref(),
            Some("2001:db8::7")
        );
        assert_eq!(
            client(
                &r,
                peer,
                &[
                    ("cf-connecting-ip", "203.0.113.1"),
                    ("cf-connecting-ip", "1.1.1.1")
                ]
            ),
            None
        );
        assert_eq!(client(&r, peer, &[("cf-connecting-ip", "a, b")]), None);
        // a list header is not read for another name
        assert_eq!(
            client(&r, peer, &[("x-forwarded-for", "203.0.113.1")]),
            None
        );
        assert!(RealIp::new(
            "bad header",
            IpMatcher::new(&["10.0.0.1".to_string()]).unwrap()
        )
        .is_err());
    }
}
