// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! What the log store keeps of a request or a stream connection.

use serde::{Deserialize, Serialize};
use std::time::{SystemTime, UNIX_EPOCH};

/// One request, or one stream connection or UDP session. Kept in the
/// write-ahead log as JSON, then as a row of a Parquet file.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize, Default)]
pub struct Record {
    /// When it started, in nanoseconds since the Unix epoch.
    pub time_ns: i64,
    /// A ULID: the start in milliseconds, then 80 random bits.
    pub id: u128,
    /// `http` or `stream`.
    pub kind: String,
    pub route_id: Option<String>,
    pub service_id: Option<String>,
    pub consumer: Option<String>,
    pub method: Option<String>,
    pub host: Option<String>,
    /// Path and query as the client sent them.
    pub uri: Option<String>,
    /// HTTP status; for a stream connection nginx's (200, 502, 1 refused).
    pub status: u16,
    pub client_ip: String,
    /// `HTTP/1.1`, `HTTP/2`, `TCP`, `UDP`...
    pub protocol: String,
    pub upstream_addr: Option<String>,
    pub upstream_status: Option<u16>,
    /// From the start to the end of the response (or of the connection).
    pub latency_ms: f64,
    /// Until the upstream's response ended.
    pub upstream_latency_ms: Option<f64>,
    /// Bytes received from the client and sent to it.
    pub request_bytes: u64,
    pub response_bytes: u64,
    pub user_agent: Option<String>,
    /// W3C trace context, lowercase hex.
    pub trace_id: Option<String>,
    pub span_id: Option<String>,
    /// The WAF profile that inspected the request, if one did.
    pub waf_profile: Option<String>,
    /// `pass`, `detected` (rules matched, let through) or `blocked`.
    pub waf_verdict: Option<String>,
    /// The logged rules matched, as JSON: `[{"id": 942100, "msg": "..."}]`.
    pub waf_rules: Option<String>,
    /// What the request's http-callout calls did, as JSON: `[{"event":
    /// "rejected", "url": "...", "status": 200, ...}]`.
    pub callouts: Option<String>,
    /// The plans decision on a call to an API under plans, as JSON:
    /// `{"decision": "allow", "reason": "key", "plan_id": ...}`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub plan: Option<String>,
}

impl Record {
    /// A digest of everything a record holds but its time and id, the same
    /// in every process and version (FNV-1a, 64 bits): with them, its place.
    /// Copies of a record that are the same are one record; copies that
    /// differ (same time and id, other fields) are records of their own.
    pub fn digest(&self) -> u64 {
        let mut h = Fnv::default();
        h.str(&self.kind);
        for v in [
            &self.route_id,
            &self.service_id,
            &self.consumer,
            &self.method,
            &self.host,
            &self.uri,
        ] {
            h.opt(v.as_deref());
        }
        h.bytes(&self.status.to_be_bytes());
        h.str(&self.client_ip);
        h.str(&self.protocol);
        h.opt(self.upstream_addr.as_deref());
        match self.upstream_status {
            Some(s) => h.bytes(&[1, (s >> 8) as u8, s as u8]),
            None => h.bytes(&[0]),
        }
        h.bytes(&self.latency_ms.to_bits().to_be_bytes());
        match self.upstream_latency_ms {
            Some(l) => {
                h.bytes(&[1]);
                h.bytes(&l.to_bits().to_be_bytes());
            }
            None => h.bytes(&[0]),
        }
        h.bytes(&self.request_bytes.to_be_bytes());
        h.bytes(&self.response_bytes.to_be_bytes());
        for v in [&self.user_agent, &self.trace_id, &self.span_id] {
            h.opt(v.as_deref());
        }
        // a record the WAF did not inspect keeps the digest it had before
        // these fields
        let waf = [&self.waf_profile, &self.waf_verdict, &self.waf_rules];
        if waf.iter().any(|v| v.is_some()) {
            h.bytes(&[1]);
            for v in waf {
                h.opt(v.as_deref());
            }
        }
        // likewise for a record without callouts
        if let Some(c) = &self.callouts {
            h.bytes(&[2]);
            h.str(c);
        }
        // likewise for a record without a plans decision
        if let Some(p) = &self.plan {
            h.bytes(&[3]);
            h.str(p);
        }
        h.0
    }

    /// Where a record sits, newest last: time, id, digest.
    pub fn place(&self) -> (i64, u128, u64) {
        (self.time_ns, self.id, self.digest())
    }

    /// A new record's id for a start time.
    pub fn new_id(time_ns: i64) -> u128 {
        let ms = (time_ns.max(0) / 1_000_000) as u128 & ((1 << 48) - 1);
        let random: u128 = rand::random::<u128>() & ((1 << 80) - 1);
        (ms << 80) | random
    }

    /// Nanoseconds since the epoch of a Unix time in seconds.
    pub fn nanos(secs: f64) -> i64 {
        (secs * 1e9) as i64
    }

    pub fn now_ns() -> i64 {
        SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map_or(0, |d| d.as_nanos() as i64)
    }
}

/// Trace and span ids of a W3C `traceparent` (`00-{trace}-{span}-{flags}`),
/// lowercased; `None` when malformed or all zeros.
pub fn traceparent(v: &str) -> Option<(String, String)> {
    let mut parts = v.trim().split('-');
    let (_version, trace, span) = (parts.next()?, parts.next()?, parts.next()?);
    parts.next()?;
    let (trace, span) = (trace.to_ascii_lowercase(), span.to_ascii_lowercase());
    let t = hex_bytes::<16>(&trace)?;
    let s = hex_bytes::<8>(&span)?;
    (t != [0; 16] && s != [0; 8]).then_some((trace, span))
}

/// FNV-1a, 64 bits, over length-prefixed fields.
struct Fnv(u64);

impl Default for Fnv {
    fn default() -> Self {
        Fnv(0xcbf2_9ce4_8422_2325)
    }
}

impl Fnv {
    fn bytes(&mut self, b: &[u8]) {
        for &x in b {
            self.0 ^= u64::from(x);
            self.0 = self.0.wrapping_mul(0x0000_0100_0000_01b3);
        }
    }

    fn str(&mut self, s: &str) {
        self.bytes(&(s.len() as u32).to_be_bytes());
        self.bytes(s.as_bytes());
    }

    fn opt(&mut self, s: Option<&str>) {
        match s {
            Some(s) => {
                self.bytes(&[1]);
                self.str(s);
            }
            None => self.bytes(&[0]),
        }
    }
}

/// `n` bytes of lowercase hex, when `s` is exactly that.
pub fn hex_bytes<const N: usize>(s: &str) -> Option<[u8; N]> {
    if s.len() != N * 2 {
        return None;
    }
    let mut out = [0u8; N];
    for (i, b) in out.iter_mut().enumerate() {
        *b = u8::from_str_radix(s.get(i * 2..i * 2 + 2)?, 16).ok()?;
    }
    Some(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_digest_is_the_same_everywhere_and_tells_copies_apart() {
        let r = Record {
            time_ns: 1,
            id: 2,
            kind: "http".into(),
            route_id: Some("r".into()),
            status: 200,
            client_ip: "10.0.0.1".into(),
            latency_ms: 1.5,
            ..Default::default()
        };
        // fixed: a cursor carries it across processes and versions
        const GOLDEN: u64 = 0xcc20_6c87_40b2_13f6;
        assert_eq!(r.digest(), GOLDEN);
        assert_eq!(
            Record {
                time_ns: 9,
                id: 9,
                ..r.clone()
            }
            .digest(),
            r.digest()
        );
        for other in [
            Record {
                status: 503,
                ..r.clone()
            },
            Record {
                route_id: None,
                ..r.clone()
            },
            Record {
                route_id: Some(String::new()),
                ..r.clone()
            },
            Record {
                consumer: Some("r".into()),
                route_id: None,
                ..r.clone()
            },
            Record {
                upstream_latency_ms: Some(0.0),
                ..r.clone()
            },
            Record {
                waf_verdict: Some("pass".into()),
                ..r.clone()
            },
            Record {
                waf_rules: Some(String::new()),
                ..r.clone()
            },
            Record {
                waf_profile: Some("p".into()),
                waf_verdict: Some("blocked".into()),
                ..r.clone()
            },
            Record {
                callouts: Some("[]".into()),
                ..r.clone()
            },
            Record {
                plan: Some("{}".into()),
                ..r.clone()
            },
        ] {
            assert_ne!(other.digest(), r.digest(), "{other:?}");
        }
    }

    #[test]
    fn ids_sort_by_time() {
        let a = Record::new_id(1_797_796_515_000_000_000);
        let b = Record::new_id(1_797_796_515_001_000_000);
        assert!(a < b);
        assert_eq!(a >> 80, 1_797_796_515_000);
    }

    #[test]
    fn records_survive_their_json() {
        let r = Record {
            time_ns: 1,
            id: u128::MAX,
            kind: "http".into(),
            route_id: Some("r1".into()),
            status: 200,
            latency_ms: 1.5,
            ..Default::default()
        };
        let back: Record = serde_json::from_slice(&serde_json::to_vec(&r).unwrap()).unwrap();
        assert_eq!(back, r);
    }

    #[test]
    fn trace_context() {
        let t = "4bf92f3577b34da6a3ce929d0e0e4736";
        assert_eq!(
            traceparent(&format!("00-{}-00F067AA0BA902B7-01", t.to_uppercase())),
            Some((t.into(), "00f067aa0ba902b7".into()))
        );
        assert_eq!(traceparent(&format!("00-{t}-00f067aa0ba902b7")), None);
        assert_eq!(traceparent(&format!("00-{t}-0000000000000000-01")), None);
        assert_eq!(traceparent("garbage"), None);
    }

    #[test]
    fn hex() {
        assert_eq!(hex_bytes::<2>("0aff"), Some([0x0a, 0xff]));
        assert_eq!(hex_bytes::<2>("0af"), None);
        assert_eq!(hex_bytes::<2>("zzzz"), None);
    }
}
