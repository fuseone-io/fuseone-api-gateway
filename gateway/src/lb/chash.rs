// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Consistent hashing, point for point as APISIX's `chash` balancer
//! (`resty.chash` from lua-resty-balancer): the same key reaches the same
//! node on both gateways, given the same nodes.
//!
//! Each node gets 160 points per unit of weight (weights divided by their
//! gcd). A node's points chain CRC32s from its id (`host\0port`): the first
//! is crc32(id ++ 0u32), each next one crc32(id ++ the previous point), the
//! u32s little-endian. The points are sorted by hash; a key goes to the
//! first point whose hash is at least crc32(key), wrapping to the first
//! point. Retries walk on from there to the next point of a node not tried.

use crate::config::Node;

/// Points per unit of weight (`CONSISTENT_POINTS`).
const POINTS: u32 = 160;

#[derive(Debug)]
pub struct Ring {
    /// (hash, index into `nodes`), sorted by hash; ties keep node order.
    points: Vec<(u32, usize)>,
    pub nodes: Vec<Node>,
}

/// The id APISIX hashes a node by: `host:port` with every `:` made a NUL
/// (an IPv6 host is bracketed first, as APISIX writes it).
fn id(n: &Node) -> Vec<u8> {
    let host = if n.host.contains(':') {
        format!("[{}]", n.host)
    } else {
        n.host.clone()
    };
    format!("{host}:{}", n.port).replace(':', "\0").into_bytes()
}

fn gcd(a: u32, b: u32) -> u32 {
    if b == 0 {
        a
    } else {
        gcd(b, a % b)
    }
}

impl Ring {
    /// The ring of `nodes` (weights above 0).
    pub fn new(nodes: Vec<Node>) -> Ring {
        let g = nodes.iter().fold(0, |acc, n| gcd(acc, n.weight)).max(1);
        let mut points = Vec::new();
        for (i, n) in nodes.iter().enumerate() {
            let mut base = crc32fast::Hasher::new();
            base.update(&id(n));
            let mut prev = 0u32;
            for _ in 0..(n.weight / g) * POINTS {
                let mut h = base.clone();
                h.update(&prev.to_le_bytes());
                prev = h.finalize();
                points.push((prev, i));
            }
        }
        // stable: equal hashes keep the order they were made in
        points.sort_by_key(|p| p.0);
        Ring { points, nodes }
    }

    /// The point `key` lands on.
    pub fn find(&self, key: &str) -> usize {
        let h = crc32fast::hash(key.as_bytes());
        let i = self.points.partition_point(|p| p.0 < h);
        if i == self.points.len() {
            0
        } else {
            i
        }
    }

    /// The nodes `key` goes to, in order: the node of its point, then the
    /// other nodes as the points after it name them.
    pub fn walk(&self, key: &str) -> impl Iterator<Item = &Node> + '_ {
        let start = self.find(key);
        let len = self.points.len();
        let mut seen = vec![false; self.nodes.len()];
        (0..len).filter_map(move |k| {
            let n = self.points[(start + k) % len].1;
            (!std::mem::replace(&mut seen[n], true)).then(|| &self.nodes[n])
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn ring(nodes: &[(&str, u16, u32)]) -> Ring {
        Ring::new(
            nodes
                .iter()
                .map(|&(h, p, w)| Node {
                    host: h.into(),
                    port: p,
                    weight: w,
                })
                .collect(),
        )
    }

    /// `node@point` for key0..key29, as resty.chash's find() gave them in
    /// APISIX 3.21 (bench/chash-vectors.lua).
    fn check(r: &Ring, expected: &str) {
        for (i, want) in expected.split(',').enumerate() {
            let key = format!("key{i}");
            let at = r.find(&key);
            let n = &r.nodes[r.points[at].1];
            assert_eq!(format!("{}:{}@{at}", n.host, n.port), want, "{key}");
        }
    }

    #[test]
    fn keys_land_where_apisix_puts_them() {
        let r = ring(&[
            ("10.0.0.1", 80, 1),
            ("10.0.0.2", 80, 1),
            ("10.0.0.3", 80, 1),
        ]);
        check(
            &r,
            "10.0.0.1:80@180,10.0.0.3:80@90,10.0.0.1:80@341,10.0.0.2:80@364,10.0.0.1:80@183,\
             10.0.0.3:80@86,10.0.0.3:80@334,10.0.0.3:80@371,10.0.0.1:80@173,10.0.0.3:80@63,\
             10.0.0.1:80@303,10.0.0.2:80@438,10.0.0.3:80@230,10.0.0.3:80@14,10.0.0.2:80@290,\
             10.0.0.3:80@450,10.0.0.1:80@242,10.0.0.1:80@6,10.0.0.3:80@281,10.0.0.2:80@433,\
             10.0.0.1:80@340,10.0.0.3:80@368,10.0.0.1:80@180,10.0.0.1:80@91,10.0.0.1:80@336,\
             10.0.0.3:80@370,10.0.0.3:80@189,10.0.0.3:80@86,10.0.0.2:80@347,10.0.0.2:80@384",
        );
        // weights 1 and 3
        let r = ring(&[("10.0.0.1", 80, 1), ("10.0.0.2", 80, 3)]);
        check(
            &r,
            "10.0.0.1:80@237,10.0.0.2:80@125,10.0.0.1:80@453,10.0.0.2:80@488,10.0.0.1:80@241,\
             10.0.0.2:80@119,10.0.0.2:80@443,10.0.0.2:80@493,10.0.0.1:80@225,10.0.0.2:80@90,\
             10.0.0.2:80@402,10.0.0.2:80@582,10.0.0.2:80@301,10.0.0.1:80@17,10.0.0.2:80@388,\
             10.0.0.2:80@600,10.0.0.1:80@312,10.0.0.1:80@8,10.0.0.2:80@375,10.0.0.2:80@577,\
             10.0.0.2:80@451,10.0.0.2:80@492,10.0.0.2:80@236,10.0.0.2:80@127,10.0.0.2:80@446,\
             10.0.0.2:80@493,10.0.0.2:80@246,10.0.0.2:80@119,10.0.0.2:80@468,10.0.0.2:80@510",
        );
        // weights 2, 2 and 4: the gcd divides them
        let r = ring(&[
            ("192.168.1.10", 1883, 2),
            ("192.168.1.11", 1883, 2),
            ("192.168.1.12", 1883, 4),
        ]);
        check(
            &r,
            "192.168.1.11:1883@245,192.168.1.12:1883@123,192.168.1.11:1883@456,\
             192.168.1.12:1883@487,192.168.1.10:1883@248,192.168.1.11:1883@121,\
             192.168.1.12:1883@451,192.168.1.12:1883@492,192.168.1.12:1883@223,\
             192.168.1.12:1883@98,192.168.1.11:1883@417,192.168.1.12:1883@569,\
             192.168.1.10:1883@309,192.168.1.12:1883@23,192.168.1.12:1883@397,\
             192.168.1.10:1883@592,192.168.1.12:1883@327,192.168.1.11:1883@6,\
             192.168.1.11:1883@383,192.168.1.10:1883@559,192.168.1.12:1883@455,\
             192.168.1.12:1883@488,192.168.1.11:1883@245,192.168.1.11:1883@130,\
             192.168.1.12:1883@454,192.168.1.10:1883@491,192.168.1.12:1883@254,\
             192.168.1.11:1883@121,192.168.1.10:1883@470,192.168.1.12:1883@514",
        );
    }

    #[test]
    fn retries_walk_the_ring_as_apisix() {
        // find("client-1") and five next() of resty.chash: the points after
        // the key's, and the order retries take the nodes in (skipping the
        // ones tried)
        let r = ring(&[
            ("10.0.0.1", 80, 1),
            ("10.0.0.2", 80, 1),
            ("10.0.0.3", 80, 1),
        ]);
        let at = r.find("client-1");
        let points: Vec<&str> = (0..6)
            .map(|k| r.nodes[r.points[(at + k) % r.points.len()].1].host.as_str())
            .collect();
        assert_eq!(
            points,
            ["10.0.0.3", "10.0.0.1", "10.0.0.3", "10.0.0.2", "10.0.0.2", "10.0.0.1"]
        );
        let order: Vec<&str> = r.walk("client-1").map(|n| n.host.as_str()).collect();
        assert_eq!(order, ["10.0.0.3", "10.0.0.1", "10.0.0.2"]);

        let r = ring(&[
            ("192.168.1.10", 1883, 2),
            ("192.168.1.11", 1883, 2),
            ("192.168.1.12", 1883, 4),
        ]);
        let order: Vec<&str> = r.walk("client-1").map(|n| n.host.as_str()).collect();
        assert_eq!(order, ["192.168.1.11", "192.168.1.12", "192.168.1.10"]);
    }

    #[test]
    fn a_node_going_moves_only_its_keys() {
        let all = ring(&[("a", 1, 1), ("b", 1, 1), ("c", 1, 1), ("d", 1, 1)]);
        let less = ring(&[("a", 1, 1), ("b", 1, 1), ("d", 1, 1)]);
        let node = |r: &Ring, k: &str| r.walk(k).next().unwrap().host.clone();
        let mut moved = 0;
        for i in 0..1000 {
            let k = format!("user-{i}");
            let before = node(&all, &k);
            let after = node(&less, &k);
            if before != "c" {
                assert_eq!(before, after, "{k} was not on c");
            } else {
                moved += 1;
            }
        }
        assert!((150..350).contains(&moved), "about a quarter on c: {moved}");
    }
}
