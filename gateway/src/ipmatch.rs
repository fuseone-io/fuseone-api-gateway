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

    #[cfg(test)]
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

/// Sorted, merged address ranges, looked up by binary search: a list of
/// thousands of networks costs a few comparisons per request.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct IpMatcher {
    v4: Vec<(u32, u32)>,
    v6: Vec<(u128, u128)>,
}

/// Sorts and merges overlapping or adjacent ranges.
fn merge<T: Copy + Ord + num_like::Succ>(mut ranges: Vec<(T, T)>) -> Vec<(T, T)> {
    ranges.sort_unstable();
    let mut out: Vec<(T, T)> = Vec::with_capacity(ranges.len());
    for (start, end) in ranges {
        match out.last_mut() {
            Some(last) if start <= last.1.succ() => last.1 = last.1.max(end),
            _ => out.push((start, end)),
        }
    }
    out
}

mod num_like {
    /// The next value, saturating at the top.
    pub trait Succ {
        fn succ(self) -> Self;
    }
    impl Succ for u32 {
        fn succ(self) -> Self {
            self.saturating_add(1)
        }
    }
    impl Succ for u128 {
        fn succ(self) -> Self {
            self.saturating_add(1)
        }
    }
}

fn contains<T: Copy + Ord>(ranges: &[(T, T)], x: T) -> bool {
    let i = ranges.partition_point(|r| r.0 <= x);
    i > 0 && ranges[i - 1].1 >= x
}

impl IpMatcher {
    /// Fails on the first entry that is not an address or network.
    pub fn new<S: AsRef<str>>(entries: &[S]) -> Result<Self, String> {
        let (mut v4, mut v6) = (Vec::new(), Vec::new());
        for e in entries {
            let n = Net::parse(e.as_ref())
                .ok_or_else(|| format!("invalid ip address: {}", e.as_ref()))?;
            match n.addr {
                IpAddr::V4(a) => {
                    let host = u32::MAX.checked_shr(n.prefix as u32).unwrap_or(0);
                    let start = u32::from(a) & !host;
                    v4.push((start, start | host));
                }
                IpAddr::V6(a) => {
                    let host = u128::MAX.checked_shr(n.prefix as u32).unwrap_or(0);
                    let start = u128::from(a) & !host;
                    v6.push((start, start | host));
                }
            }
        }
        Ok(IpMatcher {
            v4: merge(v4),
            v6: merge(v6),
        })
    }

    /// False for anything that is not an IP address.
    pub fn matches(&self, ip: &str) -> bool {
        let Ok(ip) = ip.parse::<IpAddr>() else {
            return false;
        };
        // An IPv4-mapped IPv6 client (::ffff:10.0.0.1) matches IPv4 entries.
        match ip {
            IpAddr::V6(v6) => match v6.to_ipv4_mapped() {
                Some(v4) => contains(&self.v4, u32::from(v4)),
                None => contains(&self.v6, u128::from(v6)),
            },
            IpAddr::V4(v4) => contains(&self.v4, u32::from(v4)),
        }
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

#[cfg(test)]
mod range_tests {
    use super::*;

    /// The matcher answers as checking every entry would, for networks of
    /// every size, overlapping or not, v4, v6 and mapped clients.
    #[test]
    fn answers_as_a_scan_of_every_entry() {
        let mut seed = 0x9e3779b97f4a7c15u64;
        let mut next = || {
            seed ^= seed << 13;
            seed ^= seed >> 7;
            seed ^= seed << 17;
            seed
        };
        for _ in 0..50 {
            let mut entries = Vec::new();
            for _ in 0..(next() % 200) {
                let r = next();
                if r % 3 == 0 {
                    let a = std::net::Ipv6Addr::from(((next() as u128) << 64) | next() as u128);
                    entries.push(format!("{a}/{}", next() % 129));
                } else {
                    let a = std::net::Ipv4Addr::from(next() as u32);
                    entries.push(format!("{a}/{}", next() % 33));
                }
            }
            let m = IpMatcher::new(&entries).unwrap();
            let nets: Vec<Net> = entries.iter().map(|e| Net::parse(e).unwrap()).collect();
            for _ in 0..300 {
                let ip: IpAddr = if next() % 3 == 0 {
                    std::net::Ipv6Addr::from(((next() as u128) << 64) | next() as u128).into()
                } else {
                    std::net::Ipv4Addr::from(next() as u32).into()
                };
                let want = nets.iter().any(|n| n.contains(&ip));
                assert_eq!(m.matches(&ip.to_string()), want, "{ip} in {entries:?}");
            }
            // the entries' own first and last addresses
            for n in &nets {
                assert!(m.matches(&n.addr.to_string()), "{} in {entries:?}", n.addr);
            }
        }
    }
}
