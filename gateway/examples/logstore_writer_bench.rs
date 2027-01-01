// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! What a recovery costs the writer: records of two hours wait in the
//! write-ahead log (the bucket was down), the log store starts again, reads
//! them back and uploads them. Prints, for the open (replay) and for the
//! flush, the time, the records per second, the allocations and the peak
//! heap above what was live before (the records waiting themselves).
//!
//! `cargo run --release --example logstore_writer_bench`

use std::alloc::{GlobalAlloc, Layout, System};
use std::sync::atomic::{AtomicUsize, Ordering::Relaxed};
use std::time::Instant;

use fuseone_gw::logstore::bucket;
use fuseone_gw::logstore::layout::HOUR_NS;
use fuseone_gw::logstore::record::Record;
use fuseone_gw::logstore::writer::{Config, Writer};

struct Peak;
static LIVE: AtomicUsize = AtomicUsize::new(0);
static PEAK: AtomicUsize = AtomicUsize::new(0);
static COUNT: AtomicUsize = AtomicUsize::new(0);

unsafe impl GlobalAlloc for Peak {
    unsafe fn alloc(&self, l: Layout) -> *mut u8 {
        COUNT.fetch_add(1, Relaxed);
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

fn mib(b: usize) -> f64 {
    b as f64 / (1 << 20) as f64
}

/// Runs `f`, giving its time, allocations and peak heap above the start.
fn measure<T>(f: impl FnOnce() -> T) -> (T, f64, usize, usize) {
    let base = LIVE.load(Relaxed);
    PEAK.store(base, Relaxed);
    let count = COUNT.load(Relaxed);
    let t = Instant::now();
    let out = f();
    let ms = t.elapsed().as_secs_f64() * 1e3;
    (
        out,
        ms,
        COUNT.load(Relaxed) - count,
        PEAK.load(Relaxed) - base,
    )
}

fn main() {
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    for n in [20_000u32, 100_000, 200_000] {
        let tmp = tempfile::tempdir().unwrap();
        let b = bucket::open(tmp.path().join("bucket").to_str().unwrap()).unwrap();
        let mut c = Config::new(tmp.path().join("wal"));
        c.environment = "prod".into();
        c.flush_bytes = u64::MAX;
        c.max_pending_bytes = u64::MAX;
        {
            let mut w = Writer::open(c.clone(), b.clone()).unwrap();
            // two hours, evenly
            let step = 2 * HOUR_NS / i64::from(n);
            for i in 0..n {
                w.push(&rec(i, T0 + i64::from(i) * step)).unwrap();
            }
            w.sync().unwrap();
        }
        let (w, ms, allocs, peak) = measure(|| Writer::open(c.clone(), b.clone()).unwrap());
        let mut w = w;
        let held = LIVE.load(Relaxed);
        println!(
            "{n:>7} records  open   {ms:>8.1} ms  {:>9.0} rec/s  {allocs:>9} allocs  peak +{:>7.1} MiB  (held {:.1} MiB)",
            f64::from(n) / ms * 1e3,
            mib(peak),
            mib(held)
        );
        let (done, ms, allocs, peak) = measure(|| rt.block_on(w.flush()).unwrap());
        assert_eq!(done.records, n as usize);
        println!(
            "{n:>7} records  flush  {ms:>8.1} ms  {:>9.0} rec/s  {allocs:>9} allocs  peak +{:>7.1} MiB  ({} files, {:.1} MiB)",
            f64::from(n) / ms * 1e3,
            mib(peak),
            done.files,
            mib(done.bytes)
        );
    }
}
