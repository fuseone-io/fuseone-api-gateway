// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! IP address and CIDR matching, as APISIX's `core.ip.create_ip_matcher`:
//! entries are addresses (`10.0.0.1`, `::1`) or networks (`10.0.0.0/8`).

use std::net::IpAddr;

#[derive(Debug, Clone, PartialEq)]
struct Net {
    addr: IpAddr,
    prefix: u8,
}

impl Net {
    fn parse(s: &str) -> Option<Net> {
        let (addr, prefix) = match s.split_once('/') {
            Some((a, p)) => (a, Some(p)),
            None => (s, None),
        };
        let addr: IpAddr = addr.parse().ok()?;
        let max = if addr.is_ipv4() { 32 } else { 128 };
        let prefix = match prefix {
            Some(p) => {
                let p: u8 = p.parse().ok()?;
                (p <= max).then_some(p)?
            }
            None => max,
        };
        Some(Net { addr, prefix })
    }

    fn contains(&self, ip: &IpAddr) -> bool {
        match (self.addr, ip) {
            (IpAddr::V4(net), IpAddr::V4(ip)) => {
                let mask = u32::MAX.checked_shl(32 - self.prefix as u32).unwrap_or(0);
                u32::from(net) & mask == u32::from(*ip) & mask
            }
            (IpAddr::V6(net), IpAddr::V6(ip)) => {
                let mask = u128::MAX.checked_shl(128 - self.prefix as u32).unwrap_or(0);
                u128::from(net) & mask == u128::from(*ip) & mask
            }
            _ => false,
        }
    }
}

#[derive(Debug, Clone, Default, PartialEq)]
pub struct IpMatcher {
    nets: Vec<Net>,
}

impl IpMatcher {
    /// Fails on the first entry that is not an address or network.
    pub fn new<S: AsRef<str>>(entries: &[S]) -> Result<Self, String> {
        let nets = entries
            .iter()
            .map(|e| {
                Net::parse(e.as_ref()).ok_or_else(|| format!("invalid ip address: {}", e.as_ref()))
            })
            .collect::<Result<_, _>>()?;
        Ok(IpMatcher { nets })
    }

    /// False for anything that is not an IP address.
    pub fn matches(&self, ip: &str) -> bool {
        let Ok(ip) = ip.parse::<IpAddr>() else {
            return false;
        };
        // An IPv4-mapped IPv6 client (::ffff:10.0.0.1) matches IPv4 entries.
        let ip = match ip {
            IpAddr::V6(v6) => v6.to_ipv4_mapped().map_or(ip, IpAddr::V4),
            v4 => v4,
        };
        self.nets.iter().any(|n| n.contains(&ip))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn matches_addresses_and_networks() {
        let m = IpMatcher::new(&["10.0.0.0/8", "192.168.1.7", "2001:db8::/32", "::1"]).unwrap();
        assert!(m.matches("10.200.3.4"));
        assert!(!m.matches("11.0.0.1"));
        assert!(m.matches("192.168.1.7"));
        assert!(!m.matches("192.168.1.8"));
        assert!(m.matches("2001:db8:1::5"));
        assert!(m.matches("::1"));
        assert!(!m.matches("2001:db9::1"));
        assert!(!m.matches("not-an-ip"));
        assert!(!m.matches(""));
    }

    #[test]
    fn ipv4_mapped_clients_match_ipv4_entries() {
        let m = IpMatcher::new(&["10.0.0.0/8"]).unwrap();
        assert!(m.matches("::ffff:10.1.2.3"));
    }

    #[test]
    fn zero_prefix_matches_the_whole_family() {
        let m = IpMatcher::new(&["0.0.0.0/0"]).unwrap();
        assert!(m.matches("8.8.8.8"));
        assert!(!m.matches("::1"));
    }

    #[test]
    fn rejects_invalid_entries() {
        assert_eq!(
            IpMatcher::new(&["10.0.0.0/33"]).unwrap_err(),
            "invalid ip address: 10.0.0.0/33"
        );
        assert!(IpMatcher::new(&["example.com"]).is_err());
        assert!(IpMatcher::new(&["10.0.0.1/x"]).is_err());
    }
}
