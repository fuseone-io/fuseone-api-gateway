// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! A rule file that cannot be read says nothing about the profiles: once it
//! is back, the next snapshot compiles them, though their definitions are
//! unchanged (WAF-02.1).

use fuseone_gw::{
    config::Snapshot,
    engine::compile,
    waf::{install, Options, RuleSet, Waf},
};
use serde_json::json;

#[test]
fn profile_recovers_when_the_same_rule_file_is_available_again() {
    let tmp = tempfile::tempdir().unwrap();
    let path = tmp.path().join("rules.conf");
    let saved = tmp.path().join("rules.saved");
    std::fs::write(&path, "SecRequestBodyAccess On\n").unwrap();
    let set = RuleSet::new(&Options {
        rules: path.clone(),
        error_log: None,
    })
    .unwrap();
    // as main.rs checks it at start-up
    Waf::load(&set, &Default::default()).unwrap();
    install(set);
    let load = |rev: u64, level: u8| {
        let s = json!({
            "waf_profiles":[
               {"id":"active","routes":["r"],"paranoia_level":level},
               {"id":"idle","paranoia_level":level},
               {"id":"edge","paranoia_level":level}
            ],
            "routes":[{"id":"r","uri":format!("/v{rev}"),"upstream_id":"u"}],
            "upstreams":[{"id":"u","nodes":{"up:80":1}}],
            "platform_flows":[{"id":"f","plugins":{"waf":{"profile":"edge"}}}]
        });
        compile(&Snapshot::from_json(&s.to_string()).unwrap(), rev)
    };
    let first = load(1, 1);
    assert!(first.warnings.is_empty());
    std::fs::rename(&path, &saved).unwrap();
    let unavailable = load(2, 2);
    assert!(unavailable.routes[0].error.is_some() && unavailable.flows[0].error.is_some());
    std::fs::rename(&saved, &path).unwrap();
    let retry = load(3, 2);
    let retry2 = load(4, 2);
    let control = load(5, 3);
    assert!(control.warnings.is_empty());
    for rev in [retry, retry2] {
        assert!(
            rev.routes[0].waf.is_some() && rev.flows[0].waf.is_some() && rev.warnings.is_empty(),
            "after restoring the file: route={:?}, flow={:?}",
            rev.routes[0].error,
            rev.flows[0].error
        );
    }
}
