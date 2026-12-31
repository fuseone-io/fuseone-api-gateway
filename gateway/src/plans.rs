// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Plan protection for streams that announce `api-plans`: the derived kinds
//! the control plane projects (`plan_manifests`, `plans`, `plan_access`),
//! read strictly and checked as one set, and the access lease that lets a
//! data plane admit calls to adhered APIs.

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::{json, Value};
    use std::time::{Duration, Instant};

    const API: &str = "00000000-0000-4000-8000-0000000000a1";
    const OTHER_API: &str = "00000000-0000-4000-8000-0000000000a2";
    const GOLD: &str = "00000000-0000-4000-8000-0000000000b1";
    const FREE: &str = "00000000-0000-4000-8000-0000000000b2";
    const SUB: &str = "00000000-0000-4000-8000-0000000000c1";
    const APP: &str = "00000000-0000-4000-8000-0000000000d1";
    const KEY: &str = "00000000-0000-4000-8000-0000000000e1";
    const DEPLOYMENT: &str = "00000000-0000-4000-8000-0000000000f1";
    const TOKEN: &str = "fo_example-token";
    // sha256("fo_example-token"), as the backend's PlanKeyVerifier writes it.
    const VERIFIER: &str =
        "sha256:v1:751b4e0bfbb063f7d5336c6a4420d101cdf1a196fba4659098e279a54aee2ffa";

    fn manifest(api: &str, plans: &[(&str, i64)]) -> Value {
        json!({"id": api, "deployment_id": DEPLOYMENT, "deployment_revision": 7,
            "key_header": "apikey", "key_query": null, "upstream_authorization": "reserved",
            "previous_key_headers": [], "filter": null,
            "plans": plans.iter().map(|(p, r)| json!({"plan_id": p, "revision": r})).collect::<Vec<_>>()})
    }

    fn plan(id: &str, revision: i64, api: &str, security: &str) -> Value {
        json!({"id": id, "revision": revision, "api_id": api, "security": security,
            "status": "published", "filter": null, "flows": []})
    }

    fn access(plan: &str, api: &str, verifier: &str) -> Value {
        json!({"id": SUB, "plan_id": plan, "application_id": APP, "api_id": api,
            "keys": [{"id": KEY, "verifier": verifier,
                "not_before": "2026-12-01T00:00:00Z", "not_after": "2027-01-01T00:00:00.5Z"}]})
    }

    fn whole() -> (Vec<Value>, Vec<Value>, Vec<Value>) {
        (
            vec![manifest(API, &[(GOLD, 3), (FREE, 1)])],
            vec![plan(GOLD, 3, API, "api_key"), plan(FREE, 1, API, "keyless")],
            vec![access(GOLD, API, VERIFIER)],
        )
    }

    fn build(m: &[Value], p: &[Value], a: &[Value]) -> Result<PlanSet, Vec<String>> {
        PlanSet::build(m, p, a)
    }

    fn uuid(s: &str) -> uuid::Uuid {
        s.parse().unwrap()
    }

    #[test]
    fn the_verifier_is_the_one_the_backend_writes() {
        assert_eq!(verifier_of(TOKEN), VERIFIER);
    }

    #[test]
    fn a_whole_set_indexes_manifests_and_keys() {
        let (m, p, a) = whole();
        let set = build(&m, &p, &a).unwrap();
        let manifest = set.manifest(&uuid(API)).unwrap();
        assert_eq!(manifest.key_header, "apikey");
        assert_eq!(manifest.deployment_revision, 7);
        assert_eq!(manifest.plans.len(), 2);
        assert!(set.manifest(&uuid(OTHER_API)).is_none());
        let key = set.key(TOKEN).unwrap();
        assert_eq!(
            (key.subscription, key.plan, key.api),
            (uuid(SUB), uuid(GOLD), uuid(API))
        );
        assert_eq!(key.not_before_ms, 1_796_083_200_000);
        assert_eq!(key.not_after_ms, Some(1_798_761_600_500));
        assert!(set.key("fo_other").is_none());
        assert_eq!(set.plan(&uuid(FREE)).unwrap().security, Security::Keyless);
    }

    #[test]
    fn a_manifest_with_no_plans_is_a_deliberate_closure() {
        let set = build(&[manifest(API, &[])], &[], &[]).unwrap();
        assert!(set.manifest(&uuid(API)).unwrap().plans.is_empty());
    }

    #[test]
    fn a_key_without_an_end_stays_open_ended() {
        let mut a = access(GOLD, API, VERIFIER);
        a["keys"][0]["not_after"] = Value::Null;
        let (m, p, _) = whole();
        let set = build(&m, &p, &[a]).unwrap();
        assert_eq!(set.key(TOKEN).unwrap().not_after_ms, None);
    }

    /// Each inconsistency makes the whole set unusable, and is named by
    /// the kind it was found in.
    #[test]
    fn an_inconsistent_set_is_refused_whole() {
        type Change = fn(&mut Vec<Value>, &mut Vec<Value>, &mut Vec<Value>);
        let cases: &[(&str, Change, &str)] = &[
            (
                "plan absent",
                |_, p, _| {
                    p.remove(1);
                },
                "plan_manifests ",
            ),
            (
                "other revision",
                |_, p, _| p[0]["revision"] = json!(4),
                "plan_manifests ",
            ),
            (
                "plan of another API",
                |_, p, _| p[0]["api_id"] = json!(OTHER_API),
                "plans ",
            ),
            (
                "plan in no manifest",
                |_, p, _| {
                    p.push(plan(
                        "00000000-0000-4000-8000-0000000000b9",
                        1,
                        API,
                        "keyless",
                    ))
                },
                "plans ",
            ),
            (
                "unknown security",
                |_, p, _| p[1]["security"] = json!("oauth2"),
                "plans ",
            ),
            (
                "closed plan",
                |_, p, _| p[1]["status"] = json!("closed"),
                "plans ",
            ),
            (
                "access to an absent plan",
                |_, _, a| a[0]["plan_id"] = json!("00000000-0000-4000-8000-0000000000b9"),
                "plan_access ",
            ),
            (
                "access of another API",
                |_, _, a| a[0]["api_id"] = json!(OTHER_API),
                "plan_access ",
            ),
            (
                "access to a keyless plan",
                |_, _, a| a[0]["plan_id"] = json!(FREE),
                "plan_access ",
            ),
            (
                "bad verifier",
                |_, _, a| a[0]["keys"][0]["verifier"] = json!("sha256:v1:zz"),
                "plan_access ",
            ),
            (
                "other scheme",
                |_, _, a| {
                    a[0]["keys"][0]["verifier"] = json!("sha512:v1:".to_string() + &"0".repeat(64))
                },
                "plan_access ",
            ),
            (
                "date without time",
                |_, _, a| a[0]["keys"][0]["not_before"] = json!("2026-12-01"),
                "plan_access ",
            ),
            (
                "time without zone",
                |_, _, a| a[0]["keys"][0]["not_before"] = json!("2026-12-01T00:00:00"),
                "plan_access ",
            ),
            (
                "empty interval",
                |_, _, a| a[0]["keys"][0]["not_after"] = json!("2026-12-01T00:00:00Z"),
                "plan_access ",
            ),
            (
                "same key twice",
                |_, _, a| {
                    let mut b = a[0].clone();
                    b["id"] = json!("00000000-0000-4000-8000-0000000000c2");
                    a.push(b);
                },
                "plan_access ",
            ),
            (
                "manifest twice",
                |m, _, _| m.push(m[0].clone()),
                "plan_manifests ",
            ),
            (
                "no key header",
                |m, _, _| m[0]["key_header"] = json!(""),
                "plan_manifests ",
            ),
            (
                "unknown upstream authorization",
                |m, _, _| m[0]["upstream_authorization"] = json!("forward"),
                "plan_manifests ",
            ),
            (
                "unknown field",
                |m, _, _| m[0]["extra"] = json!(true),
                "plan_manifests ",
            ),
            (
                "missing field",
                |_, p, _| {
                    p[0].as_object_mut().unwrap().remove("security");
                },
                "plans ",
            ),
            ("not an object", |_, _, a| a[0] = json!(5), "plan_access "),
        ];
        for (name, change, prefix) in cases {
            let (mut m, mut p, mut a) = whole();
            change(&mut m, &mut p, &mut a);
            let errors = build(&m, &p, &a)
                .err()
                .unwrap_or_else(|| panic!("{name}: accepted"));
            assert!(
                errors.iter().any(|e| e.starts_with(prefix)),
                "{name}: {errors:?}"
            );
        }
    }

    fn grant(issued: i64, not_after: i64) -> Grant {
        Grant {
            environment_id: "env-1".into(),
            config_revision: 7,
            access_generation: 3,
            issued_at_unix_ms: issued,
            not_after_unix_ms: not_after,
        }
    }

    const T: i64 = 1_798_000_000_000;
    const MIN: i64 = 60_000;

    #[test]
    fn a_lease_admits_until_the_margin_before_its_end() {
        let now = Instant::now();
        let lease = Lease::live(grant(T, T + 5 * MIN), T, now).unwrap();
        assert!(lease.admits(T, now));
        assert!(lease.admits(T + 4 * MIN - 1, now));
        // The end is exclusive and the margin is taken from it.
        assert!(!lease.admits(T + 4 * MIN, now));
        assert!(!lease.admits(T + 6 * MIN, now));
    }

    #[test]
    fn the_monotonic_clock_bounds_a_wall_clock_set_back() {
        let at = Instant::now();
        let lease = Lease::live(grant(T, T + 5 * MIN), T, at).unwrap();
        let later = at + Duration::from_millis((4 * MIN) as u64);
        // The wall clock went back a minute: time since receipt still counts.
        assert!(!lease.admits(T + 3 * MIN, later));
        assert!(lease.admits(T + 3 * MIN, later - Duration::from_millis(1)));
    }

    #[test]
    fn a_clock_off_by_more_than_the_margin_takes_no_lease() {
        let now = Instant::now();
        for local in [T - MIN - 1, T + MIN + 1] {
            assert!(
                Lease::live(grant(T, T + 5 * MIN), local, now).is_err(),
                "{local}"
            );
        }
        for local in [T - MIN, T + MIN] {
            assert!(
                Lease::live(grant(T, T + 5 * MIN), local, now).is_ok(),
                "{local}"
            );
        }
    }

    #[test]
    fn a_lease_ending_before_it_starts_is_refused() {
        let now = Instant::now();
        assert!(Lease::live(grant(T, T), T, now).is_err());
        assert!(Lease::live(grant(T, T - 1), T, now).is_err());
    }

    #[test]
    fn a_cached_lease_counts_from_the_wall_clock_and_refuses_one_set_back() {
        let now = Instant::now();
        let g = grant(T, T + 5 * MIN);
        let lease = Lease::cached(g.clone(), T + 10, T + MIN, now).unwrap();
        assert!(lease.admits(T + MIN, now));
        assert!(!lease.admits(T + MIN, now + Duration::from_millis((3 * MIN) as u64)));
        assert!(!lease.admits(T + 4 * MIN, now));
        // Earlier than when it was received: the clock cannot be trusted.
        assert!(Lease::cached(g, T + 10, T + 9, now).is_err());
    }

    fn snapshot(
        kinds: Option<(Vec<Value>, Vec<Value>, Vec<Value>)>,
        pair: Option<Pair>,
    ) -> crate::config::Snapshot {
        let mut s = crate::config::Snapshot::default();
        if let Some((m, p, a)) = kinds {
            s.plan_manifests = Some(m);
            s.plans = Some(p);
            s.plan_access = Some(a);
        }
        s.access_pair = pair;
        s
    }

    const PAIR: Pair = Pair {
        revision: 7,
        generation: 3,
    };

    #[test]
    fn access_takes_only_a_lease_of_its_pair() {
        let mut warnings = Vec::new();
        let access = Access::compile(&snapshot(Some(whole()), Some(PAIR)), &mut warnings);
        assert!(warnings.is_empty(), "{warnings:?}");
        assert!(matches!(access.state(), PlanState::Ready(_)));
        let now = Instant::now();
        let mut other = grant(T, T + 5 * MIN);
        other.access_generation = 2;
        assert!(!access.install(Some(Arc::new(Lease::live(other, T, now).unwrap()))));
        assert!(access.lease().is_none());
        assert!(access.install(Some(Arc::new(
            Lease::live(grant(T, T + 5 * MIN), T, now).unwrap()
        ))));
        assert!(access.lease().is_some());
        assert!(access.install(None));
        assert!(access.lease().is_none());
    }

    #[test]
    fn access_without_plan_kinds_is_absent_and_a_partial_set_is_broken() {
        let mut warnings = Vec::new();
        let access = Access::compile(&snapshot(None, None), &mut warnings);
        assert!(matches!(access.state(), PlanState::Absent));
        assert!(warnings.is_empty());

        let mut s = snapshot(Some(whole()), Some(PAIR));
        s.plan_access = None;
        let access = Access::compile(&s, &mut warnings);
        assert!(matches!(access.state(), PlanState::Broken));
        assert!(
            warnings.iter().any(|w| w.starts_with("plan ")),
            "{warnings:?}"
        );

        let mut warnings = Vec::new();
        let (m, mut p, a) = whole();
        p.remove(0);
        let access = Access::compile(&snapshot(Some((m, p, a)), Some(PAIR)), &mut warnings);
        assert!(matches!(access.state(), PlanState::Broken));
        assert!(!warnings.is_empty());
    }
}
