// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! What a script costs a request: an empty request function, one that
//! reads three variables and sets a header, and one that answers; then a
//! body function rewriting a 2 KiB JSON answer. Prints the median of five
//! runs of 20,000 calls each, after a warm-up (the engine already loaded).
//!
//! `cargo run --release --example script_bench`

use fuseone_gw::plugins::testutil_bench::{body_once, request_once};
use std::time::Instant;

fn median(mut runs: Vec<f64>) -> f64 {
    runs.sort_by(|a, b| a.partial_cmp(b).unwrap());
    runs[runs.len() / 2]
}

fn bench(name: &str, f: &mut dyn FnMut()) {
    const N: usize = 20_000;
    for _ in 0..1000 {
        f();
    }
    let runs = (0..5)
        .map(|_| {
            let t = Instant::now();
            for _ in 0..N {
                f();
            }
            t.elapsed().as_secs_f64() / N as f64 * 1e6
        })
        .collect();
    println!("{name:<40} {:>8.2} µs/call", median(runs));
}

fn main() {
    let mut empty = request_once("function request(r) {}");
    bench("request: empty", &mut empty);
    let mut header = request_once(
        "function request(r) { if (r.header('x-tenant') === 'acme' && r.method === 'GET') \
         r.setHeader('x-tier', r.path.length > 3 ? 'gold' : 'free'); }",
    );
    bench("request: 3 reads, 1 header", &mut header);
    let mut answer = request_once(
        "function request(r) { return r.respond(403, {message: 'no', path: r.path}); }",
    );
    bench("request: respond JSON", &mut answer);
    let doc = format!(
        "{{\"items\": [{}], \"secret\": \"s\"}}",
        (0..40)
            .map(|i| format!("{{\"id\": {i}, \"name\": \"item {i}\"}}"))
            .collect::<Vec<_>>()
            .join(",")
    );
    let mut body = body_once(
        "function body(r, t) { const d = JSON.parse(t); delete d.secret; return JSON.stringify(d); }",
        &doc,
    );
    bench(&format!("body: rewrite {} B JSON", doc.len()), &mut body);
    let mut same = body_once("function body(r, t) { return t; }", &doc);
    bench(&format!("body: return the same {} B", doc.len()), &mut same);
}
