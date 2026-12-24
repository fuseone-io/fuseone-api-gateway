// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! What a reload that changes one route's URI costs with WAF profiles in
//! the snapshot: ten profiles over a rule set of 250 rules, bound to ten
//! routes, then bound to none. Each reload compiles the snapshot while the
//! one before it is still in use, as the gateway does. Prints the median of
//! 12 reloads, after one that starts from nothing.
//!
//! `cargo run --release --example waf_reload_bench`

use std::time::Instant;

use fuseone_gw::config::Snapshot;
use fuseone_gw::engine::compile;
use fuseone_gw::waf::{install, Options, RuleSet};
use serde_json::{json, Value};

fn snapshot(bound: bool, uri: &str) -> Snapshot {
    let profiles: Vec<Value> = (0..10)
        .map(|i| {
            let routes: Vec<String> = if bound { vec![format!("r{i}")] } else { vec![] };
            json!({"id": format!("p{i}"), "paranoia_level": 1 + i % 4,
                   "remove_rules": [format!("{}", 10_000 + i)], "routes": routes})
        })
        .collect();
    let routes: Vec<Value> = (0..10)
        .map(|i| {
            let uri = if i == 0 {
                uri.to_string()
            } else {
                format!("/r{i}")
            };
            json!({"id": format!("r{i}"), "uri": uri, "upstream_id": "u"})
        })
        .collect();
    let s = json!({
        "waf_profiles": profiles,
        "routes": routes,
        "upstreams": [{"id": "u", "nodes": {"up:80": 1}}]
    });
    Snapshot::from_json(&s.to_string()).unwrap()
}

fn main() {
    let dir = tempfile::tempdir().unwrap();
    let rules = dir.path().join("rules.conf");
    let mut text = String::from("SecRequestBodyAccess On\n");
    for i in 0..250 {
        text.push_str(&format!(
            "SecRule ARGS:p{i} \"@contains x{i}\" \"id:{},phase:1,pass,log,msg:'rule {i}'\"\n",
            10_000 + i
        ));
    }
    std::fs::write(&rules, text).unwrap();
    for bound in [true, false] {
        // Each scenario starts with no previously checked definitions.
        install(
            RuleSet::new(&Options {
                rules: rules.clone(),
                error_log: None,
            })
            .unwrap(),
        );
        let started = Instant::now();
        let mut live = compile(&snapshot(bound, "/v0"), 1);
        let first = started.elapsed();
        let mut times = Vec::new();
        for i in 1..=12 {
            let started = Instant::now();
            let next = compile(&snapshot(bound, &format!("/v{i}")), 1 + i);
            times.push(started.elapsed());
            live = next;
        }
        assert!(live.warnings.is_empty(), "{:?}", live.warnings);
        times.sort();
        let mid = times.len() / 2;
        let label = if bound {
            "bound to ten routes"
        } else {
            "bound to none"
        };
        println!(
            "profiles {label:20} first {:>8.2?}  reload median {:>8.2?}  (min {:.2?}, max {:.2?})",
            first,
            (times[mid - 1] + times[mid]) / 2,
            times[0],
            times[times.len() - 1]
        );
    }
}
