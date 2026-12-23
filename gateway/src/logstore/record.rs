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
}

impl Record {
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
