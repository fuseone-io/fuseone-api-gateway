// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! What choosing the platform flows of a request costs: 0, 100 and 500
//! flows that never apply to it (exact URIs, prefixes, a mix with hosts,
//! methods and vars), then a path a few of them apply to. Prints the
//! median of five runs of the time per request.
//!
//! `cargo run --release --example flow_selection_bench`

use std::time::Instant;

use fuseone_gw::config::Snapshot;
use fuseone_gw::engine::compile;
use fuseone_gw::plugins::{PluginCtx, RequestInfo};
use http::HeaderMap;
use serde_json::{json, Value};

fn flows(n: usize, kind: &str) -> Vec<Value> {
    (0..n)
        .map(|i| match kind {
            "exact" => {
                json!({"id": format!("f{i}"), "uris": [format!("/flow/{i}")], "plugins": {}})
            }
            "prefix" => {
                json!({"id": format!("f{i}"), "uris": [format!("/flow{i}/*")], "plugins": {}})
            }
            _ => match i % 4 {
                0 => json!({"id": format!("f{i}"), "uris": [format!("/flow/{i}")], "plugins": {}}),
                1 => json!({"id": format!("f{i}"), "uris": [format!("/p{i}/*"), format!("/q/{i}")],
                            "methods": ["POST"], "plugins": {}}),
                2 => json!({"id": format!("f{i}"), "uris": [format!("/v/{i}")],
                            "vars": [["http_x_flow", "==", "1"]], "plugins": {}}),
                _ => json!({"id": format!("f{i}"), "uris": [format!("/h{i}/*")],
                            "hosts": [format!("h{i}.example.com")], "plugins": {}}),
            },
        })
        .collect()
}

fn main() {
    let headers = HeaderMap::new();
    let req = |path| RequestInfo {
        method: "GET",
        path,
        query: None,
        host: "api.example.com",
        headers: &headers,
        client_ip: "10.0.0.1",
        https: false,
        http10: false,
        route_id: "r",
        service_id: None,
    };
    let ctx = PluginCtx::default();
    for kind in ["exact", "prefix", "mix"] {
        for n in [0, 100, 500] {
            let s = Snapshot::from_json(&json!({"platform_flows": flows(n, kind)}).to_string())
                .unwrap();
            let c = compile(&s, 1);
            for path in ["/orders/42", "/flow/7"] {
                let r = req(path);
                let found = c.flows_for(&r, &ctx).len();
                let iters = 200_000;
                let mut runs: Vec<f64> = (0..5)
                    .map(|_| {
                        let t = Instant::now();
                        for _ in 0..iters {
                            std::hint::black_box(c.flows_for(std::hint::black_box(&r), &ctx));
                        }
                        t.elapsed().as_nanos() as f64 / iters as f64
                    })
                    .collect();
                runs.sort_by(f64::total_cmp);
                println!(
                    "{kind:>6} {n:>4} flows  {path:<11} applies {found}  {:>9.1} ns",
                    runs[2]
                );
            }
        }
    }
}
