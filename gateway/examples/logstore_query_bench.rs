// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! What a log store page costs: one hour of 8k, 32k and 96k records
//! (written 32k a file), queried for the newest 1 and 100, an exact trace,
//! a rare text and an absent one. Prints the median of five runs after a
//! warm-up, rows and row groups read, and the peak heap of the query.
//! Then one hour of 8k records in 32, 125 and 500 files (before the
//! compactor merges them), for the newest one.
//!
//! `cargo run --release --example logstore_query_bench`

use std::alloc::{GlobalAlloc, Layout, System};
use std::sync::atomic::{AtomicUsize, Ordering::Relaxed};
use std::time::Instant;

use fuseone_gw::logstore::bucket;
use fuseone_gw::logstore::layout::HOUR_NS;
use fuseone_gw::logstore::query::{run, Query};
use fuseone_gw::logstore::record::Record;
use fuseone_gw::logstore::writer::{Config, Writer};

struct Peak;
static LIVE: AtomicUsize = AtomicUsize::new(0);
static PEAK: AtomicUsize = AtomicUsize::new(0);

unsafe impl GlobalAlloc for Peak {
    unsafe fn alloc(&self, l: Layout) -> *mut u8 {
        let now = LIVE.fetch_add(l.size(), Relaxed) + l.size();
        PEAK.fetch_max(now, Relaxed);
        unsafe { System.alloc(l) }
    }
    unsafe fn dealloc(&self, p: *mut u8, l: Layout) {
        LIVE.fetch_sub(l.size(), Relaxed);
        unsafe { System.dealloc(p, l) }
    }
    unsafe fn realloc(&self, p: *mut u8, l: Layout, n: usize) -> *mut u8 {
        let now = if n > l.size() {
            LIVE.fetch_add(n - l.size(), Relaxed) + n - l.size()
        } else {
            LIVE.fetch_sub(l.size() - n, Relaxed) - (l.size() - n)
        };
        PEAK.fetch_max(now, Relaxed);
        unsafe { System.realloc(p, l, n) }
    }
}

#[global_allocator]
static A: Peak = Peak;

// 2026-12-22T10:00:00Z
const T0: i64 = 1_797_933_600 * 1_000_000_000;

fn rec(i: u32, ns: i64) -> Record {
    Record {
        time_ns: ns,
        id: ((ns as u128) << 16) | (i & 0xffff) as u128,
        kind: "http".into(),
        route_id: Some(format!("route-{}", i % 40)),
        service_id: Some(format!("svc-{}", i % 7)),
        consumer: i.is_multiple_of(2).then(|| format!("consumer-{}", i % 100)),
        method: Some(["GET", "POST", "PUT"][i as usize % 3].into()),
        host: Some("api.example.com".into()),
        uri: Some(format!(
            "/v1/orders/{i}/items?page={}&sort=created_at",
            i % 9
        )),
        status: [200, 200, 201, 404, 503][i as usize % 5],
        client_ip: format!("10.{}.{}.{}", i % 7, i % 200, i % 250),
        protocol: "HTTP/1.1".into(),
        upstream_addr: Some(format!("10.1.0.{}:8080", i % 16)),
        upstream_status: Some(200),
        latency_ms: f64::from(i % 900) / 3.0,
        upstream_latency_ms: Some(f64::from(i % 800) / 3.0),
        request_bytes: 512,
        response_bytes: 2048,
        user_agent: Some("Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/131.0".into()),
        trace_id: Some(format!("{:032x}", u128::from(i) * 7919 + 1)),
        span_id: Some(format!("{:016x}", u64::from(i) + 1)),
        waf_profile: None,
        waf_verdict: None,
        waf_rules: None,
        callouts: None,
        plan: None,
    }
}

fn measure(rt: &tokio::runtime::Runtime, b: &bucket::Bucket, n: u32, name: &str, q: &Query) {
    let _ = rt.block_on(run(b, q)).unwrap();
    let mut took = Vec::new();
    let mut peak = 0;
    let mut last = None;
    for _ in 0..5 {
        let live = LIVE.load(Relaxed);
        PEAK.store(live, Relaxed);
        let t = Instant::now();
        let page = rt.block_on(run(b, q)).unwrap();
        took.push(t.elapsed().as_secs_f64() * 1e3);
        peak = peak.max(PEAK.load(Relaxed) - live);
        last = Some(page);
    }
    took.sort_by(f64::total_cmp);
    let page = last.unwrap();
    println!(
        "{n:>6} rows {name:<12} {:>8.2} ms  found {:>4}  rows read {:>6}  row groups {}/{} skipped  peak {:>6.1} MiB",
        took[2],
        page.records.len(),
        page.scanned.rows,
        page.scanned.row_groups_skipped,
        page.scanned.row_groups,
        peak as f64 / 1048576.0
    );
}

fn main() {
    let rt = tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
        .unwrap();
    for n in [8_000u32, 32_000, 96_000] {
        let tmp = tempfile::tempdir().unwrap();
        let b = bucket::open(tmp.path().join("bucket").to_str().unwrap()).unwrap();
        rt.block_on(async {
            let mut c = Config::new(tmp.path().join("wal"));
            c.environment = "prod".into();
            let mut w = Writer::open(c, b.clone()).unwrap();
            // within one hour, ascending, 32k a file
            let step = (HOUR_NS / 2) / i64::from(n);
            for chunk in (0..n).collect::<Vec<_>>().chunks(32_000) {
                for &i in chunk {
                    w.push(&rec(i, T0 + i64::from(i) * step)).unwrap();
                }
                w.flush().await.unwrap();
            }
        });
        let base = Query {
            environment: "prod".into(),
            from_ns: T0 - HOUR_NS,
            to_ns: T0 + HOUR_NS,
            ..Default::default()
        };
        let probe = n / 3;
        let cases: Vec<(&str, Query)> = vec![
            (
                "limit 1",
                Query {
                    limit: 1,
                    ..base.clone()
                },
            ),
            (
                "limit 100",
                Query {
                    limit: 100,
                    ..base.clone()
                },
            ),
            (
                "trace",
                Query {
                    limit: 100,
                    trace_id: Some(format!("{:032x}", u128::from(probe) * 7919 + 1)),
                    ..base.clone()
                },
            ),
            (
                "rare text",
                Query {
                    limit: 100,
                    text: Some(format!("/ORDERS/{probe}/")),
                    ..base.clone()
                },
            ),
            (
                "absent text",
                Query {
                    limit: 100,
                    text: Some("nowhere-to-be-found".into()),
                    ..base.clone()
                },
            ),
        ];
        for (name, q) in cases {
            measure(&rt, &b, n, name, &q);
        }
    }
    for files in [32u32, 125, 500] {
        let n = 8_000u32;
        let tmp = tempfile::tempdir().unwrap();
        let b = bucket::open(tmp.path().join("bucket").to_str().unwrap()).unwrap();
        rt.block_on(async {
            let mut c = Config::new(tmp.path().join("wal"));
            c.environment = "prod".into();
            let mut w = Writer::open(c, b.clone()).unwrap();
            let step = (HOUR_NS / 2) / i64::from(n);
            for chunk in (0..n).collect::<Vec<_>>().chunks((n / files) as usize) {
                for &i in chunk {
                    w.push(&rec(i, T0 + i64::from(i) * step)).unwrap();
                }
                w.flush().await.unwrap();
            }
        });
        let q = Query {
            environment: "prod".into(),
            from_ns: T0 - HOUR_NS,
            to_ns: T0 + HOUR_NS,
            limit: 1,
            ..Default::default()
        };
        measure(&rt, &b, n, &format!("{files} files"), &q);
    }
}
