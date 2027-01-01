// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The decision for a call to a route bound to an adhered API (contract,
//! section 6), taken right after the route is matched and before the WAF,
//! any plugin or any log: the credential is removed from the request
//! first, whatever the decision.

#[cfg(test)]
pub(crate) mod tests {
    use super::*;
    use crate::plans::{wall_ms, Access, Grant, Lease, Pair};
    use pingora::http::RequestHeader;
    use serde_json::{json, Value};
    use std::sync::Arc;
    use std::time::Instant;
    use uuid::Uuid;

    pub(crate) const API: &str = "00000000-0000-4000-8000-0000000000a1";
    pub(crate) const OTHER_API: &str = "00000000-0000-4000-8000-0000000000a2";
    pub(crate) const GOLD: &str = "00000000-0000-4000-8000-0000000000b1";
    pub(crate) const FREE: &str = "00000000-0000-4000-8000-0000000000b2";
    pub(crate) const OTHER_PLAN: &str = "00000000-0000-4000-8000-0000000000b3";
    pub(crate) const SUB: &str = "00000000-0000-4000-8000-0000000000c1";
    pub(crate) const SUB2: &str = "00000000-0000-4000-8000-0000000000c2";
    pub(crate) const SUB_OTHER: &str = "00000000-0000-4000-8000-0000000000c3";
    pub(crate) const DEPLOYMENT: &str = "00000000-0000-4000-8000-0000000000f1";
    pub(crate) const ENV: &str = "00000000-0000-4000-8000-00000000e001";
    pub(crate) const KEY: &str = "fo_gold-key";
    pub(crate) const KEY2: &str = "fo_gold-key-2";
    pub(crate) const OTHER_KEY: &str = "fo_other-api-key";
    pub(crate) const LATE_KEY: &str = "fo_late-key";

    fn uuid(s: &str) -> Uuid {
        s.parse().unwrap()
    }

    pub(crate) fn key_row(id: &str, token: &str, from: &str, to: Option<&str>) -> Value {
        json!({"id": id, "verifier": crate::plans::verifier_of(token), "not_before": from, "not_after": to})
    }

    pub(crate) fn plan(id: &str, api: &str, security: &str, filter: Value, flows: Value) -> Value {
        json!({"id": id, "revision": 1, "api_id": api, "security": security,
            "status": "published", "filter": filter, "flows": flows})
    }

    pub(crate) fn manifest(
        api: &str,
        deployment: &str,
        plans: &[&str],
        filter: Value,
        upstream_authorization: &str,
    ) -> Value {
        json!({"id": api, "deployment_id": deployment, "deployment_revision": 7,
            "key_header": "apikey", "key_query": null,
            "upstream_authorization": upstream_authorization,
            "previous_key_headers": ["x-old-key"], "filter": filter,
            "plans": plans.iter().map(|p| json!({"plan_id": p, "revision": 1})).collect::<Vec<_>>()})
    }

    pub(crate) fn access(id: &str, plan: &str, api: &str, app: &str, keys: Vec<Value>) -> Value {
        json!({"id": id, "plan_id": plan, "application_id": app, "api_id": api, "keys": keys})
    }

    /// Gold (key) and free (keyless) plans of API, a key plan of another
    /// API, and their subscriptions.
    pub(crate) struct Kinds {
        pub manifests: Vec<Value>,
        pub plans: Vec<Value>,
        pub access: Vec<Value>,
    }

    pub(crate) fn kinds() -> Kinds {
        Kinds {
            manifests: vec![
                manifest(API, DEPLOYMENT, &[GOLD, FREE], Value::Null, "reserved"),
                manifest(
                    OTHER_API,
                    "00000000-0000-4000-8000-0000000000f2",
                    &[OTHER_PLAN],
                    Value::Null,
                    "reserved",
                ),
            ],
            plans: vec![
                plan(GOLD, API, "api_key", Value::Null, json!([])),
                plan(FREE, API, "keyless", Value::Null, json!([])),
                plan(OTHER_PLAN, OTHER_API, "api_key", Value::Null, json!([])),
            ],
            access: vec![
                access(
                    SUB,
                    GOLD,
                    API,
                    "00000000-0000-4000-8000-0000000000d1",
                    vec![
                        key_row(
                            "00000000-0000-4000-8000-0000000000e1",
                            KEY,
                            "2026-01-01T00:00:00Z",
                            None,
                        ),
                        key_row(
                            "00000000-0000-4000-8000-0000000000e4",
                            LATE_KEY,
                            "2999-01-01T00:00:00Z",
                            None,
                        ),
                    ],
                ),
                access(
                    SUB2,
                    GOLD,
                    API,
                    "00000000-0000-4000-8000-0000000000d2",
                    vec![key_row(
                        "00000000-0000-4000-8000-0000000000e2",
                        KEY2,
                        "2026-01-01T00:00:00Z",
                        None,
                    )],
                ),
                access(
                    SUB_OTHER,
                    OTHER_PLAN,
                    OTHER_API,
                    "00000000-0000-4000-8000-0000000000d1",
                    vec![key_row(
                        "00000000-0000-4000-8000-0000000000e3",
                        OTHER_KEY,
                        "2026-01-01T00:00:00Z",
                        None,
                    )],
                ),
            ],
        }
    }

    pub(crate) fn snapshot_of(k: &Kinds, routes: Value) -> crate::config::Snapshot {
        let mut s = crate::config::Snapshot::from_json(
            &json!({"routes": routes, "plan_manifests": k.manifests,
                "plans": k.plans, "plan_access": k.access})
            .to_string(),
        )
        .unwrap();
        s.access_pair = Some(Pair {
            revision: 7,
            generation: 3,
        });
        s.access_environment = ENV.into();
        s
    }

    fn lease() -> Arc<Lease> {
        let now = wall_ms();
        let grant = Grant {
            environment_id: ENV.into(),
            config_revision: 7,
            access_generation: 3,
            issued_at_unix_ms: now,
            not_after_unix_ms: now + 300_000,
        };
        Arc::new(Lease::live(grant, now, Instant::now()).unwrap())
    }

    pub(crate) fn leased(access: &Access) {
        assert!(access.install(Some(lease())), "lease not installed");
    }

    fn access_of(k: &Kinds) -> Access {
        let mut warnings = Vec::new();
        let a = Access::compile(&snapshot_of(k, json!([])), &mut warnings);
        assert!(warnings.is_empty(), "{warnings:?}");
        a
    }

    pub(crate) fn binding() -> Binding {
        Binding {
            api_id: uuid(API),
            deployment_id: uuid(DEPLOYMENT),
            deployment_revision: 7,
        }
    }

    fn request(method: &str, uri: &str, headers: &[(&str, &str)]) -> RequestHeader {
        let mut r = RequestHeader::build(method, uri.as_bytes(), None).unwrap();
        for (k, v) in headers {
            r.append_header(k.to_string(), *v).unwrap();
        }
        r
    }

    fn decide(a: &Access, r: &mut RequestHeader) -> Gate {
        let path = r.uri.path().to_string();
        gate(a, &binding(), r, &path, wall_ms())
    }

    fn status(g: &Gate) -> u16 {
        match g {
            Gate::Refused(s) => *s,
            Gate::Selected(_) => 200,
            Gate::Preflight => 0,
        }
    }

    fn with_key(key: &str) -> RequestHeader {
        request("GET", "/orders/1", &[("apikey", key)])
    }

    #[test]
    fn a_plan_route_is_unavailable_without_a_whole_set_or_a_lease() {
        let k = kinds();
        let a = access_of(&k);
        assert_eq!(status(&decide(&a, &mut with_key(KEY))), 503, "no lease");

        let mut broken = kinds();
        broken.plans.remove(0);
        let mut warnings = Vec::new();
        let b = Access::compile(&snapshot_of(&broken, json!([])), &mut warnings);
        assert_eq!(status(&decide(&b, &mut with_key(KEY))), 503, "broken set");

        let absent = Access::default();
        assert_eq!(
            status(&decide(&absent, &mut with_key(KEY))),
            503,
            "no plan kinds"
        );

        leased(&a);
        let mut other = binding();
        other.api_id = uuid("00000000-0000-4000-8000-0000000000a9");
        let mut r = with_key(KEY);
        assert_eq!(
            status(&gate(&a, &other, &mut r, "/orders/1", wall_ms())),
            503,
            "no manifest"
        );
        let mut other = binding();
        other.deployment_revision = 6;
        let mut r = with_key(KEY);
        assert_eq!(
            status(&gate(&a, &other, &mut r, "/orders/1", wall_ms())),
            503,
            "other deployment"
        );
    }

    #[test]
    fn a_lease_past_its_admission_end_is_unavailable() {
        let a = access_of(&kinds());
        leased(&a);
        let mut r = with_key(KEY);
        let late = wall_ms() + 300_000 - 60_000;
        assert_eq!(
            status(&gate(&a, &binding(), &mut r, "/orders/1", late)),
            503
        );
    }

    #[test]
    fn a_manifest_with_no_plans_refuses_every_call() {
        let mut k = kinds();
        k.manifests[0]["plans"] = json!([]);
        k.plans.retain(|p| p["api_id"] != API);
        k.access.retain(|a| a["api_id"] != API);
        let a = access_of(&k);
        leased(&a);
        assert_eq!(status(&decide(&a, &mut with_key(KEY))), 403);
        assert_eq!(
            status(&decide(&a, &mut request("GET", "/orders/1", &[]))),
            403
        );
    }

    #[test]
    fn an_ambiguous_or_forbidden_source_is_a_bad_request() {
        let a = access_of(&kinds());
        leased(&a);
        for (name, mut r) in [
            (
                "two key headers",
                request("GET", "/orders/1", &[("apikey", KEY), ("apikey", KEY2)]),
            ),
            (
                "header and query",
                request("GET", "/orders/1?apikey=x", &[("apikey", KEY)]),
            ),
            (
                "query while disabled",
                request("GET", "/orders/1?apikey=fo_gold-key", &[]),
            ),
            (
                "previous header",
                request("GET", "/orders/1", &[("x-old-key", KEY)]),
            ),
            (
                "bearer while reserved",
                request(
                    "GET",
                    "/orders/1",
                    &[("apikey", KEY), ("authorization", "Bearer abc")],
                ),
            ),
            (
                "bearer alone while reserved",
                request("GET", "/orders/1", &[("authorization", "bearer abc")]),
            ),
            (
                "empty bearer while reserved",
                request("GET", "/orders/1", &[("authorization", "Bearer")]),
            ),
        ] {
            assert_eq!(status(&decide(&a, &mut r)), 400, "{name}");
        }
    }

    #[test]
    fn a_key_that_gives_no_access_is_unauthorized() {
        let a = access_of(&kinds());
        leased(&a);
        for (name, mut r) in [
            ("unknown key", with_key("fo_nobody")),
            ("key of another API", with_key(OTHER_KEY)),
            ("key not yet valid", with_key(LATE_KEY)),
            ("empty key", with_key("")),
        ] {
            assert_eq!(status(&decide(&a, &mut r)), 401, "{name}");
        }
    }

    #[test]
    fn without_a_keyless_plan_a_missing_key_is_unauthorized() {
        let mut k = kinds();
        k.manifests[0]["plans"] = json!([{"plan_id": GOLD, "revision": 1}]);
        k.plans.retain(|p| p["id"] != FREE);
        let a = access_of(&k);
        leased(&a);
        assert_eq!(
            status(&decide(&a, &mut request("GET", "/orders/1", &[]))),
            401
        );
    }

    #[test]
    fn a_key_selects_its_plan_and_no_key_selects_the_keyless_plan() {
        let a = access_of(&kinds());
        leased(&a);
        match decide(&a, &mut with_key(KEY)) {
            Gate::Selected(s) => assert_eq!(
                (s.api, s.plan, s.subscription),
                (uuid(API), uuid(GOLD), Some(uuid(SUB)))
            ),
            other => panic!("{other:?}"),
        }
        match decide(&a, &mut request("GET", "/orders/1", &[])) {
            Gate::Selected(s) => assert_eq!((s.plan, s.subscription), (uuid(FREE), None)),
            other => panic!("{other:?}"),
        }
        // Other schemes of Authorization never select a plan by themselves.
        match decide(
            &a,
            &mut request("GET", "/orders/1", &[("authorization", "Basic YTpi")]),
        ) {
            Gate::Selected(s) => assert_eq!(s.plan, uuid(FREE)),
            other => panic!("{other:?}"),
        }
    }

    #[test]
    fn the_credential_never_reaches_anything_after_the_decision() {
        let a = access_of(&kinds());
        leased(&a);
        // Accepted, refused before the decision (no lease), and refused by it.
        let idle = access_of(&kinds());
        for (name, access, headers, uri) in [
            (
                "accepted",
                &a,
                vec![("apikey", KEY), ("authorization", "Basic YTpi")],
                "/orders/1?page=2",
            ),
            (
                "unknown key",
                &a,
                vec![("apikey", "fo_nobody")],
                "/orders/1",
            ),
            ("no lease", &idle, vec![("apikey", KEY)], "/orders/1"),
            ("previous header", &a, vec![("x-old-key", KEY)], "/orders/1"),
            (
                "query while disabled",
                &a,
                vec![],
                "/orders/1?page=2&apikey=fo_gold-key&x=1",
            ),
        ] {
            let mut r = request("GET", uri, &headers);
            let _ = decide(access, &mut r);
            for h in ["apikey", "x-old-key", "authorization"] {
                assert!(r.headers.get(h).is_none(), "{name}: {h} left");
            }
            let q = r.uri.query().unwrap_or_default().to_string();
            assert!(
                !q.contains("apikey") && !q.contains("fo_"),
                "{name}: query {q}"
            );
            if uri.contains("page=2") {
                assert!(q.contains("page=2"), "{name}: other arguments dropped: {q}");
            }
            assert_eq!(r.uri.path(), "/orders/1", "{name}");
        }
    }

    #[test]
    fn passthrough_leaves_authorization_to_the_upstream() {
        let mut k = kinds();
        k.manifests[0]["upstream_authorization"] = json!("passthrough");
        let a = access_of(&k);
        leased(&a);
        let mut r = request(
            "GET",
            "/orders/1",
            &[("apikey", KEY), ("authorization", "Bearer upstream-token")],
        );
        assert_eq!(status(&decide(&a, &mut r)), 200);
        assert_eq!(
            r.headers.get("authorization").unwrap(),
            "Bearer upstream-token"
        );
        assert!(r.headers.get("apikey").is_none());
    }

    #[test]
    fn only_a_valid_cors_preflight_is_let_through_before_the_decision() {
        let a = access_of(&kinds());
        leased(&a);
        let mut pre = request(
            "OPTIONS",
            "/orders/1",
            &[
                ("origin", "https://app"),
                ("access-control-request-method", "POST"),
            ],
        );
        assert!(matches!(decide(&a, &mut pre), Gate::Preflight));
        // Even without a lease: a preflight reaches no upstream.
        let idle = access_of(&kinds());
        let mut pre = request(
            "OPTIONS",
            "/orders/1",
            &[
                ("origin", "https://app"),
                ("access-control-request-method", "POST"),
            ],
        );
        assert!(matches!(decide(&idle, &mut pre), Gate::Preflight));
        for headers in [
            vec![("origin", "https://app")],
            vec![("access-control-request-method", "POST")],
            vec![],
        ] {
            let mut r = request("OPTIONS", "/orders/1", &headers);
            assert!(
                !matches!(decide(&a, &mut r), Gate::Preflight),
                "{headers:?}"
            );
        }
    }

    #[test]
    fn a_mandatory_filter_refusing_a_selected_call_is_forbidden() {
        let filter = |mode: &str, paths: Value| json!({"mode": mode, "rules": [{"id": "r1", "methods": ["GET"], "paths": paths}]});
        for (name, api_filter, plan_filter, path, want) in [
            (
                "API deny matching",
                filter("deny", json!(["/orders/*"])),
                Value::Null,
                "/orders/1",
                403,
            ),
            (
                "API deny other path",
                filter("deny", json!(["/admin"])),
                Value::Null,
                "/orders/1",
                200,
            ),
            (
                "plan allow not matching",
                Value::Null,
                filter("allow", json!(["/public/*"])),
                "/orders/1",
                403,
            ),
            (
                "plan allow matching",
                Value::Null,
                filter("allow", json!(["/orders/*"])),
                "/orders/1",
                200,
            ),
            (
                "exact path",
                Value::Null,
                filter("allow", json!(["/orders"])),
                "/orders/1",
                403,
            ),
            (
                "prefix does not take the bare path",
                Value::Null,
                filter("allow", json!(["/orders/*"])),
                "/orders",
                403,
            ),
        ] {
            let mut k = kinds();
            k.manifests[0]["filter"] = api_filter;
            k.plans[0]["filter"] = plan_filter;
            let a = access_of(&k);
            leased(&a);
            let mut r = request("GET", path, &[("apikey", KEY)]);
            assert_eq!(
                status(&gate(&a, &binding(), &mut r, path, wall_ms())),
                want,
                "{name}"
            );
        }
    }

    #[test]
    fn a_route_reads_its_binding_strictly() {
        let ok = json!({"plan_binding": {"api_id": API, "deployment_id": DEPLOYMENT, "deployment_revision": 7}});
        assert_eq!(Binding::of(Some(&ok)).unwrap(), Some(binding()));
        assert_eq!(Binding::of(Some(&json!({"uri": "/"}))).unwrap(), None);
        assert_eq!(Binding::of(None).unwrap(), None);
        for bad in [
            json!({"plan_binding": null}),
            json!({"plan_binding": {"api_id": API}}),
            json!({"plan_binding": {"api_id": "x", "deployment_id": DEPLOYMENT, "deployment_revision": 7}}),
            json!({"plan_binding": {"api_id": API, "deployment_id": DEPLOYMENT, "deployment_revision": 0}}),
            json!({"plan_binding": {"api_id": API, "deployment_id": DEPLOYMENT, "deployment_revision": 7, "extra": 1}}),
        ] {
            assert!(Binding::of(Some(&bad)).is_err(), "{bad}");
        }
    }
}
