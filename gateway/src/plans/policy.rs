// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Mandatory filters and the flows of a plan: their policies are built by
//! the gateway's own plugin compiler, with the counters scoped by the
//! gateway (environment, API, plan, policy and subscription, or the
//! effective client address on a keyless plan).

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plans::call::tests::*;
    use crate::plans::call::{gate, Gate};
    use crate::plans::wall_ms;
    use crate::plugins::{testutil, PluginCtx};
    use pingora::http::RequestHeader;
    use serde_json::{json, Value};

    fn route(plugins: Value) -> Value {
        json!([{"id": "r", "uri": "/orders/*", "plugins": plugins,
            "upstream": {"type": "roundrobin", "nodes": {"127.0.0.1:1": 1}},
            "plan_binding": {"api_id": API, "deployment_id": DEPLOYMENT, "deployment_revision": 7}}])
    }

    fn flow(id: &str, methods: Value, paths: Value, request: Value, response: Value) -> Value {
        json!({"id": id, "methods": methods, "paths": paths, "request": request, "response": response})
    }

    fn limit(id: &str, count: u64) -> Value {
        json!({"id": id, "name": "limit-count", "config": {"count": count, "time_window": 60, "rejected_code": 429}})
    }

    fn compiled(k: &Kinds, plugins: Value) -> crate::engine::Compiled {
        let c = crate::engine::compile(&snapshot_of(k, route(plugins)), 1);
        // A broken set takes no lease: its calls must still answer 503.
        if c.access.ready() {
            leased(&c.access);
        }
        c
    }

    /// A call through the decision and the pipeline: the status answered,
    /// 0 when it would be proxied, and what the plugins left.
    fn call(
        c: &crate::engine::Compiled,
        method: &str,
        path: &str,
        key: Option<&str>,
        ip: &str,
    ) -> (u16, PluginCtx) {
        let r = c.router.find("h", path, method).expect("route");
        let route = &c.routes[r];
        let mut ctx = PluginCtx::default();
        if let Some(b) = &route.plan {
            let mut head = RequestHeader::build(method, path.as_bytes(), None).unwrap();
            if let Some(k) = key {
                head.append_header("apikey", k).unwrap();
            }
            match gate(&c.access, b, &mut head, path, wall_ms()) {
                Gate::Selected(s) => crate::plans::call::admit(&mut ctx, s),
                Gate::Refused(status) => return (status, ctx),
                Gate::Preflight => {}
            }
        }
        let mut req = testutil::Req::get(path).method(method).with_ip(ip);
        req.route_id = route.id.clone();
        let flows = c.flows_for(&req.info(), &ctx);
        let out = testutil::block_on(crate::pipeline::run(
            c,
            route,
            &flows,
            &req.info(),
            &mut ctx,
        ));
        (out.err().map_or(0, |r| r.status), ctx)
    }

    fn with_flows(gold: Value, free: Value) -> Kinds {
        let mut k = kinds();
        k.plans[0]["flows"] = gold;
        k.plans[1]["flows"] = free;
        k
    }

    #[test]
    fn counters_are_kept_per_subscription_and_per_address_on_keyless() {
        let k = with_flows(
            json!([flow(
                "f1",
                json!([]),
                json!([]),
                json!([limit("quota", 1)]),
                json!([])
            )]),
            json!([flow(
                "f1",
                json!([]),
                json!([]),
                json!([limit("quota", 1)]),
                json!([])
            )]),
        );
        let c = compiled(&k, json!({}));
        assert!(c.warnings.is_empty(), "{:?}", c.warnings);
        assert_eq!(call(&c, "GET", "/orders/1", Some(KEY), "10.0.0.1").0, 0);
        assert_eq!(
            call(&c, "GET", "/orders/1", Some(KEY), "10.0.0.2").0,
            429,
            "same subscription"
        );
        assert_eq!(
            call(&c, "GET", "/orders/1", Some(KEY2), "10.0.0.1").0,
            0,
            "another subscription"
        );
        assert_eq!(call(&c, "GET", "/orders/1", None, "10.0.0.1").0, 0);
        assert_eq!(
            call(&c, "GET", "/orders/1", None, "10.0.0.1").0,
            429,
            "same address"
        );
        assert_eq!(
            call(&c, "GET", "/orders/1", None, "10.0.0.2").0,
            0,
            "another address"
        );
        // A new revision of the configuration keeps the counts.
        let again = compiled(&k, json!({}));
        assert_eq!(
            call(&again, "GET", "/orders/1", Some(KEY), "10.0.0.1").0,
            429
        );
    }

    #[test]
    fn flows_apply_to_the_methods_and_paths_they_name() {
        let k = with_flows(
            json!([flow(
                "writes",
                json!(["POST"]),
                json!(["/orders/*"]),
                json!([limit("w", 1)]),
                json!([])
            )]),
            json!([]),
        );
        let c = compiled(&k, json!({}));
        for _ in 0..3 {
            assert_eq!(call(&c, "GET", "/orders/1", Some(KEY), "10.0.0.1").0, 0);
        }
        assert_eq!(call(&c, "POST", "/orders/1", Some(KEY), "10.0.0.1").0, 0);
        assert_eq!(call(&c, "POST", "/orders/1", Some(KEY), "10.0.0.1").0, 429);
    }

    #[test]
    fn header_policies_and_resource_filters_run_for_the_selected_plan() {
        let k = with_flows(
            json!([flow(
                "f1",
                json!([]),
                json!([]),
                json!([{"id": "tag", "name": "proxy-rewrite", "config": {"headers": {"set": {"x-plan": "gold"}}}},
                       {"id": "ro", "name": "resource-filtering", "config": {"mode": "deny", "rules": [{"id": "no-delete", "methods": ["DELETE"], "paths": ["/orders/*"]}]}}]),
                json!([{"id": "resp", "name": "response-rewrite", "config": {"headers": {"set": {"x-served": "gold"}}}}])
            )]),
            json!([]),
        );
        let c = compiled(&k, json!({}));
        assert!(c.warnings.is_empty(), "{:?}", c.warnings);
        let (status, ctx) = call(&c, "GET", "/orders/1", Some(KEY), "10.0.0.1");
        assert_eq!(status, 0);
        assert!(
            ctx.set_headers
                .iter()
                .any(|(k, v)| k == "x-plan" && v == "gold"),
            "{:?}",
            ctx.set_headers
        );
        assert!(ctx
            .responders
            .iter()
            .any(|p| p.name() == "response-rewrite"));
        assert_eq!(
            call(&c, "DELETE", "/orders/1", Some(KEY), "10.0.0.1").0,
            403
        );
        // The keyless plan has none of them.
        let (_, ctx) = call(&c, "GET", "/orders/1", None, "10.0.0.1");
        assert!(ctx.set_headers.iter().all(|(k, _)| k != "x-plan"));
    }

    #[test]
    fn a_policy_the_gateway_cannot_build_as_written_breaks_the_whole_set() {
        let bad: &[(&str, Value)] = &[
            (
                "unknown policy",
                json!({"id": "p", "name": "no-such-policy", "config": {}}),
            ),
            (
                "authentication",
                json!({"id": "p", "name": "key-auth", "config": {}}),
            ),
            (
                "response policy in the request list",
                json!({"id": "p", "name": "response-rewrite", "config": {"headers": {}}}),
            ),
            (
                "scoped counter key",
                json!({"id": "p", "name": "limit-count", "config": {"count": 1, "time_window": 60, "key": "remote_addr"}}),
            ),
            (
                "counter group",
                json!({"id": "p", "name": "limit-count", "config": {"count": 1, "time_window": 60, "group": "g"}}),
            ),
            (
                "counter rules",
                json!({"id": "p", "name": "limit-count", "config": {"count": 1, "time_window": 60, "rules": []}}),
            ),
            (
                "invalid counter",
                json!({"id": "p", "name": "limit-count", "config": {"count": "many", "time_window": 60}}),
            ),
            (
                "rewrite of the path",
                json!({"id": "p", "name": "proxy-rewrite", "config": {"uri": "/x"}}),
            ),
            (
                "redis limit-req",
                json!({"id": "p", "name": "limit-req", "config": {"rate": 1, "burst": 0, "policy": "redis"}}),
            ),
            (
                "bad filter",
                json!({"id": "p", "name": "resource-filtering", "config": {"mode": "maybe", "rules": []}}),
            ),
            (
                "plugin meta",
                json!({"id": "p", "name": "ip-restriction", "config": {"whitelist": ["10.0.0.0/8"], "_meta": {"disable": true}}}),
            ),
            (
                "bad id",
                json!({"id": "P Q", "name": "ip-restriction", "config": {"whitelist": ["10.0.0.0/8"]}}),
            ),
        ];
        for (name, policy) in bad {
            let k = with_flows(
                json!([flow("f1", json!([]), json!([]), json!([policy]), json!([]))]),
                json!([]),
            );
            let c = compiled(&k, json!({}));
            assert!(!c.access.ready(), "{name}: accepted");
            assert!(
                c.warnings.iter().any(|w| w.starts_with("plans ")),
                "{name}: {:?}",
                c.warnings
            );
            assert_eq!(
                call(&c, "GET", "/orders/1", Some(KEY), "10.0.0.1").0,
                503,
                "{name}"
            );
        }
        let flows: &[(&str, Value)] = &[
            (
                "unknown field",
                json!([{"id": "f1", "request": [], "response": [], "extra": 1}]),
            ),
            (
                "bad path",
                json!([flow(
                    "f1",
                    json!([]),
                    json!(["orders"]),
                    json!([]),
                    json!([])
                )]),
            ),
            (
                "bad method",
                json!([flow(
                    "f1",
                    json!(["FETCH"]),
                    json!([]),
                    json!([]),
                    json!([])
                )]),
            ),
            ("not a list", json!({})),
        ];
        for (name, f) in flows {
            let c = compiled(&with_flows(f.clone(), json!([])), json!({}));
            assert!(!c.access.ready(), "{name}: accepted");
        }
        let mut k = kinds();
        k.plans[0]["filter"] = json!({"mode": "allow", "rules": []});
        assert!(!compiled(&k, json!({})).access.ready(), "empty filter");
        let mut k = kinds();
        k.manifests[0]["previous_key_headers"] = json!(["Authorization"]);
        assert!(
            !compiled(&k, json!({})).access.ready(),
            "reserved previous header"
        );
    }

    #[test]
    fn a_redis_password_is_taken_only_as_a_secret_reference() {
        let policy = |password: &str| {
            json!([flow(
                "f1",
                json!([]),
                json!([]),
                json!([{"id": "q", "name": "limit-count",
                "config": {"count": 1, "time_window": 60, "policy": "redis",
                    "redis_host": "127.0.0.1", "redis_password": password}}]),
                json!([])
            )])
        };
        let plain = compiled(&with_flows(policy("hunter2"), json!([])), json!({}));
        assert!(!plain.access.ready());
        assert!(
            plain.warnings.iter().all(|w| !w.contains("hunter2")),
            "{:?}",
            plain.warnings
        );
        let mut s = snapshot_of(
            &with_flows(policy("$secret://vault/kv/redis"), json!([])),
            route(json!({})),
        );
        assert_eq!(s.plan_errors, Vec::<String>::new());
        s.plans.as_mut().unwrap()[0]["flows"][0]["request"][0]["config"]["redis_password"] =
            json!("resolved");
        let c = crate::engine::compile(&s, 1);
        assert!(c.access.ready(), "{:?}", c.warnings);
    }

    #[test]
    fn a_bound_route_answers_503_with_its_own_authentication_or_a_bad_binding() {
        let c = compiled(&kinds(), json!({"key-auth": {}}));
        assert!(c.routes[0].error.is_some());
        let mut routes = route(json!({}));
        routes[0]["plan_binding"] = json!({"api_id": API});
        let c = crate::engine::compile(&snapshot_of(&kinds(), routes), 1);
        assert!(c.routes[0].error.is_some());
        assert!(c.routes[0].plan.is_none());
    }

    #[test]
    fn filters_match_the_routed_method_and_path() {
        let f = Filter::parse(
            &json!({"mode": "deny", "rules": [
            {"id": "a", "methods": ["GET"], "paths": ["/a", "/b/*"]},
            {"id": "c", "paths": ["/*"]}]}),
            "filter",
        )
        .unwrap()
        .unwrap();
        assert!(f.refuses("POST", "/x"));
        let f = Filter::parse(
            &json!({"mode": "allow", "rules": [
            {"id": "a", "methods": ["GET"], "paths": ["/a", "/b/*"]}]}),
            "filter",
        )
        .unwrap()
        .unwrap();
        assert!(!f.refuses("GET", "/a"));
        assert!(f.refuses("GET", "/a/1"));
        assert!(!f.refuses("GET", "/b/1"));
        assert!(!f.refuses("GET", "/b/"));
        assert!(f.refuses("GET", "/b"));
        assert!(f.refuses("POST", "/a"));
        assert!(Filter::parse(&Value::Null, "filter").unwrap().is_none());
    }
}
