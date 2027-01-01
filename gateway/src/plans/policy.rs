// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Mandatory filters and the flows of a plan: their policies are built by
//! the gateway's own plugin compiler, with the counters scoped by the
//! gateway (environment, API, plan, policy and subscription, or the
//! effective client address on a keyless plan).

use crate::plans::{Plan, Security};
use crate::plugins::{self, Consumers, Outcome, Plugin, PluginCtx, PluginRef, Reply, RequestInfo};
use serde::Deserialize;
use serde_json::{Map, Value};
use std::collections::HashSet;
use std::fmt;
use std::sync::Arc;

const METHODS: &[&str] = &["GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"];
const MAX_FILTER_RULES: usize = 128;
const MAX_PATHS: usize = 64;
const MAX_FLOWS: usize = 64;
const MAX_POLICIES: usize = 32;

/// The policies a plan's flows take in P1, and the list each goes in.
const POLICIES: &[(&str, List)] = &[
    ("limit-count", List::Request),
    ("limit-req", List::Request),
    ("ip-restriction", List::Request),
    ("proxy-rewrite", List::Request),
    ("resource-filtering", List::Request),
    ("response-rewrite", List::Response),
];

#[derive(Clone, Copy, PartialEq, Eq)]
enum List {
    Request,
    Response,
}

fn valid_id(id: &str) -> bool {
    let b = id.as_bytes();
    !b.is_empty()
        && b.len() <= 63
        && (b[0].is_ascii_lowercase() || b[0].is_ascii_digit())
        && b.iter()
            .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || *c == b'-' || *c == b'_')
}

fn valid_methods(methods: &[String]) -> bool {
    let mut seen = HashSet::new();
    methods
        .iter()
        .all(|m| METHODS.contains(&m.as_str()) && seen.insert(m.as_str()))
}

/// A path as the router matches it: exact, or a prefix written `/a/*`.
#[derive(Debug, Clone, PartialEq, Eq)]
enum PathPattern {
    Exact(String),
    /// Everything under the prefix, which ends in `/`.
    Prefix(String),
}

impl PathPattern {
    fn parse(p: &str) -> Option<PathPattern> {
        if !p.starts_with('/') || p.chars().count() > 512 || p.contains("//") {
            return None;
        }
        if p.chars()
            .any(|c| c <= ' ' || c == '\u{7f}' || matches!(c, '?' | '#' | '\\' | '%'))
        {
            return None;
        }
        let (body, prefix) = match p.strip_suffix('*') {
            Some(b) if b.ends_with('/') => (b, true),
            Some(_) => return None,
            None => (p, false),
        };
        if body.contains('*') {
            return None;
        }
        if body != "/"
            && body
                .trim_matches('/')
                .split('/')
                .any(|s| s.is_empty() || s == "." || s == "..")
        {
            return None;
        }
        Some(if prefix {
            PathPattern::Prefix(body.to_string())
        } else {
            PathPattern::Exact(body.to_string())
        })
    }

    fn matches(&self, path: &str) -> bool {
        match self {
            PathPattern::Exact(p) => path == p,
            PathPattern::Prefix(p) => path.starts_with(p.as_str()),
        }
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct FilterDoc {
    mode: String,
    rules: Vec<RuleDoc>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct RuleDoc {
    id: String,
    #[serde(default)]
    methods: Vec<String>,
    paths: Vec<String>,
}

#[derive(Debug)]
struct Rule {
    methods: Vec<String>,
    paths: Vec<PathPattern>,
}

/// A mandatory filter: `allow` refuses what no rule matches, `deny` what
/// a rule matches, by the method and the normalized path that selected
/// the route.
#[derive(Debug)]
pub struct Filter {
    allow: bool,
    rules: Vec<Rule>,
}

impl Filter {
    /// Reads a filter; `null` is none. Errors name `field`, never a value.
    pub fn parse(v: &Value, field: &str) -> Result<Option<Filter>, String> {
        Self::parse_with_ids(v, field, &mut HashSet::new())
    }

    fn parse_with_ids(
        v: &Value,
        field: &str,
        ids: &mut HashSet<String>,
    ) -> Result<Option<Filter>, String> {
        if v.is_null() {
            return Ok(None);
        }
        let doc = FilterDoc::deserialize(v).map_err(|_| format!("{field}: not a filter"))?;
        let allow = match doc.mode.as_str() {
            "allow" => true,
            "deny" => false,
            _ => return Err(format!("{field}: mode is allow or deny")),
        };
        if doc.rules.is_empty() || doc.rules.len() > MAX_FILTER_RULES {
            return Err(format!("{field}: between 1 and {MAX_FILTER_RULES} rules"));
        }
        let mut rules = Vec::with_capacity(doc.rules.len());
        for (i, r) in doc.rules.into_iter().enumerate() {
            if !valid_id(&r.id) || !ids.insert(r.id.clone()) {
                return Err(format!("{field}: rules[{i}]: invalid or repeated id"));
            }
            if !valid_methods(&r.methods) {
                return Err(format!("{field}: rules[{i}]: invalid methods"));
            }
            if r.paths.is_empty() || r.paths.len() > MAX_PATHS {
                return Err(format!(
                    "{field}: rules[{i}]: between 1 and {MAX_PATHS} paths"
                ));
            }
            let paths = r
                .paths
                .iter()
                .map(|p| PathPattern::parse(p))
                .collect::<Option<Vec<_>>>()
                .ok_or_else(|| format!("{field}: rules[{i}]: invalid path"))?;
            rules.push(Rule {
                methods: r.methods,
                paths,
            });
        }
        Ok(Some(Filter { allow, rules }))
    }

    pub fn refuses(&self, method: &str, path: &str) -> bool {
        let hit = self.rules.iter().any(|r| {
            (r.methods.is_empty() || r.methods.iter().any(|m| m == method))
                && r.paths.iter().any(|p| p.matches(path))
        });
        hit != self.allow
    }
}

/// `resource-filtering`: a filter in a flow's request list.
struct ResourceFilter(Filter);

impl Plugin for ResourceFilter {
    fn name(&self) -> &'static str {
        "resource-filtering"
    }
    fn priority(&self) -> i32 {
        0
    }
    fn access(&self, req: &RequestInfo, _ctx: &mut PluginCtx, _c: &Consumers) -> Outcome {
        if self.0.refuses(req.method, req.path) {
            Outcome::Reply(Reply::message(403, "Forbidden"))
        } else {
            Outcome::Continue
        }
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct FlowDoc {
    id: String,
    #[serde(default)]
    name: Option<String>,
    #[serde(default)]
    methods: Vec<String>,
    #[serde(default)]
    paths: Vec<String>,
    request: Vec<PolicyDoc>,
    response: Vec<PolicyDoc>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct PolicyDoc {
    id: String,
    name: String,
    config: Map<String, Value>,
}

/// A flow of a plan: its policies run on the calls it matches (no methods
/// or no paths: all).
pub struct PlanFlow {
    methods: Vec<String>,
    paths: Vec<PathPattern>,
    pub request: Vec<PluginRef>,
    pub response: Vec<PluginRef>,
}

impl PlanFlow {
    pub fn applies(&self, method: &str, path: &str) -> bool {
        (self.methods.is_empty() || self.methods.iter().any(|m| m == method))
            && (self.paths.is_empty() || self.paths.iter().any(|p| p.matches(path)))
    }
}

/// A plan as the gateway enforces it: its mandatory filter and its flows.
#[derive(Default)]
pub struct CompiledPlan {
    pub filter: Option<Filter>,
    pub flows: Vec<PlanFlow>,
}

impl fmt::Debug for CompiledPlan {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("CompiledPlan")
            .field("filter", &self.filter)
            .field("flows", &self.flows.len())
            .finish()
    }
}

impl CompiledPlan {
    /// The flows of a call, in the published order.
    pub fn flows_for<'a>(
        &'a self,
        method: &'a str,
        path: &'a str,
    ) -> impl Iterator<Item = &'a PlanFlow> + 'a {
        self.flows.iter().filter(move |f| f.applies(method, path))
    }

    /// Builds `plan`'s filter and flows. `environment` scopes the counters.
    pub fn build(plan: &Plan, environment: &str) -> Result<CompiledPlan, String> {
        // ParsePlanRules uses a single namespace for every id in the plan.
        let mut ids = HashSet::new();
        let filter = Filter::parse_with_ids(&plan.filter, "filter", &mut ids)?;
        let docs = Vec::<FlowDoc>::deserialize(&plan.flows)
            .map_err(|_| "flows: not a list of flows".to_string())?;
        if docs.len() > MAX_FLOWS {
            return Err(format!("flows: at most {MAX_FLOWS}"));
        }
        let mut flows = Vec::with_capacity(docs.len());
        for (i, d) in docs.into_iter().enumerate() {
            let field = format!("flows[{i}]");
            if !valid_id(&d.id) || !ids.insert(d.id.clone()) {
                return Err(format!("{field}: invalid or repeated id"));
            }
            if d.name
                .as_ref()
                .is_some_and(|name| name.chars().count() > 255)
            {
                return Err(format!("{field}: name is too long"));
            }
            if !valid_methods(&d.methods) {
                return Err(format!("{field}: invalid methods"));
            }
            if d.paths.len() > MAX_PATHS {
                return Err(format!("{field}: at most {MAX_PATHS} paths"));
            }
            let paths = d
                .paths
                .iter()
                .map(|p| PathPattern::parse(p))
                .collect::<Option<Vec<_>>>()
                .ok_or_else(|| format!("{field}: invalid path"))?;
            if d.request.len() + d.response.len() > MAX_POLICIES {
                return Err(format!("{field}: at most {MAX_POLICIES} policies"));
            }
            let mut build = |list: List, docs: Vec<PolicyDoc>| -> Result<Vec<PluginRef>, String> {
                let name = if list == List::Request {
                    "request"
                } else {
                    "response"
                };
                docs.into_iter()
                    .enumerate()
                    .map(|(j, p)| {
                        let field = format!("{field}.{name}[{j}]");
                        if !valid_id(&p.id) || !ids.insert(p.id.clone()) {
                            return Err(format!("{field}: invalid or repeated id"));
                        }
                        policy(plan, environment, list, p, &mut ids)
                            .map_err(|e| format!("{field}: {e}"))
                    })
                    .collect()
            };
            let request = build(List::Request, d.request)?;
            let response = build(List::Response, d.response)?;
            flows.push(PlanFlow {
                methods: d.methods,
                paths,
                request,
                response,
            });
        }
        Ok(CompiledPlan { filter, flows })
    }
}

/// Native plugin readers allow extension fields for compatibility. Plan
/// policies must be understood in full. Use the plugins' own field names.
fn check_settings(name: &str, conf: &Map<String, Value>) -> Result<(), String> {
    use std::sync::OnceLock;
    static COUNT: OnceLock<Value> = OnceLock::new();
    static REQ: OnceLock<Value> = OnceLock::new();
    static IP: OnceLock<Value> = OnceLock::new();
    let schema = match name {
        "limit-count" => COUNT.get_or_init(plugins::limit_count::schema),
        "limit-req" => REQ.get_or_init(plugins::limit_req::schema),
        "ip-restriction" => IP.get_or_init(plugins::restrictions::IpRestriction::schema),
        _ => return Ok(()),
    };
    if conf.keys().any(|k| schema["properties"].get(k).is_none()) {
        return Err("unknown policy setting".into());
    }
    if let Some(nodes) = conf.get("redis_sentinels").and_then(Value::as_array) {
        for node in nodes.iter().filter_map(Value::as_object) {
            if node.keys().any(|k| !matches!(k.as_str(), "host" | "port")) {
                return Err("unknown sentinel setting".into());
            }
        }
    }
    Ok(())
}

/// Keep the native shapes for header changes, but never silently drop a
/// flat entry alongside structured changes, or write a different identity.
fn check_headers(h: &Map<String, Value>, list: List) -> Result<(), String> {
    let check = |name: &str| -> Result<(), String> {
        if http::HeaderName::from_bytes(name.as_bytes()).is_err() {
            return Err("invalid header name".into());
        }
        if list == List::Request
            && (name.eq_ignore_ascii_case("apikey")
                || crate::proxy::CONSUMER_HEADERS
                    .iter()
                    .any(|n| name.eq_ignore_ascii_case(n)))
        {
            return Err("reserved identity header".into());
        }
        Ok(())
    };
    let pairs = |map: &Map<String, Value>| -> Result<(), String> {
        for (name, value) in map {
            check(name)?;
            if value
                .as_str()
                .is_some_and(|v| http::HeaderValue::from_str(v).is_err())
            {
                return Err("invalid header value".into());
            }
        }
        Ok(())
    };
    if h.is_empty() {
        return Err("empty headers".into());
    }
    let structured = h.iter().any(|(k, v)| {
        matches!(k.as_str(), "set" | "add" | "remove")
            && (list == List::Request || v.is_object() || v.is_array())
    });
    if !structured {
        return pairs(h);
    }
    for (op, v) in h {
        match (op.as_str(), v) {
            ("set" | "add", Value::Object(m)) if !m.is_empty() => pairs(m)?,
            ("remove", Value::Array(names)) if !names.is_empty() => {
                for name in names {
                    check(name.as_str().ok_or("invalid header name")?)?;
                }
            }
            ("add", Value::Array(lines)) if list == List::Response => {
                for line in lines {
                    let (name, value) = line
                        .as_str()
                        .and_then(|s| s.split_once(':'))
                        .ok_or("invalid header")?;
                    check(name.trim_end())?;
                    http::HeaderValue::from_str(value).map_err(|_| "invalid header value")?;
                }
            }
            _ => return Err("invalid or mixed header changes".into()),
        }
    }
    Ok(())
}

/// One policy, built by the gateway's compiler with the scope it owes.
fn policy(
    plan: &Plan,
    environment: &str,
    list: List,
    p: PolicyDoc,
    ids: &mut HashSet<String>,
) -> Result<PluginRef, String> {
    let Some((_, want)) = POLICIES.iter().find(|(n, _)| *n == p.name) else {
        return Err("not a policy of plans".into());
    };
    if *want != list {
        return Err(format!("{} goes in the other list", p.name));
    }
    let mut conf = p.config;
    if conf.keys().any(|k| k.starts_with('_')) {
        return Err("plugin meta settings are not taken".into());
    }
    if conf.values().any(crate::secrets::has_ref) {
        return Err("unresolved reference in plan policy".into());
    }
    check_settings(&p.name, &conf)?;
    match p.name.as_str() {
        "limit-count" | "limit-req" => {
            if ["key", "key_type", "group", "rules"]
                .iter()
                .any(|k| conf.contains_key(*k))
            {
                return Err("a plan's counters are scoped by the gateway".into());
            }
            // As the backend writes them: fixed amounts, never a template
            // resolved per request.
            if p.name == "limit-count" {
                let amount = |field: &str| {
                    conf.get(field)
                        .and_then(Value::as_u64)
                        .filter(|n| *n > 0)
                        .ok_or("count and time_window must be positive integers")
                };
                amount("count")?;
                let window = amount("time_window")?;
                // The native sliding window keeps two intervals. Check
                // both its multiplication and the native timer addition.
                let factor = if conf.get("window_type").and_then(Value::as_str) == Some("sliding") {
                    2
                } else {
                    1
                };
                window
                    .checked_mul(factor)
                    .and_then(|n| {
                        std::time::Instant::now().checked_add(std::time::Duration::from_secs(n))
                    })
                    .ok_or("time_window exceeds the timer range")?;
            }
            let key = match plan.security {
                Security::ApiKey => "consumer_name",
                Security::Keyless => "remote_addr",
            };
            conf.insert("key_type".into(), Value::from("var"));
            conf.insert("key".into(), Value::from(key));
        }
        "proxy-rewrite" | "response-rewrite" => {
            let Some(headers) = conf
                .get("headers")
                .and_then(Value::as_object)
                .filter(|_| conf.len() == 1)
            else {
                return Err(format!("a plan's {} changes headers only", p.name));
            };
            check_headers(headers, list)?;
        }
        "resource-filtering" => {
            let f = Filter::parse_with_ids(&Value::Object(conf), "config", ids)?
                .ok_or("config: not a filter")?;
            return Ok(Arc::new(ResourceFilter(f)));
        }
        _ => {}
    }
    let owner = format!("plan:{environment}:{}:{}:{}", plan.api_id, plan.id, p.id);
    match plugins::build(&p.name, &Value::Object(conf), &owner, &Default::default()) {
        Ok(Some(built)) => Ok(Arc::from(built)),
        Ok(None) => Err("not built by this gateway".into()),
        Err(plugins::BuildError::Unsupported(_)) => Err("not supported by this gateway".into()),
        // The builder's message can quote a setting: keep only the reason.
        Err(plugins::BuildError::Invalid(_)) => Err("invalid settings".into()),
    }
}

/// Redis passwords of plan policies written other than as a secret
/// reference: read before references are resolved.
pub fn plain_secrets(plans: Option<&Vec<Value>>) -> Vec<String> {
    let mut errors = Vec::new();
    for (i, plan) in plans.into_iter().flatten().enumerate() {
        let name = plan
            .get("id")
            .and_then(Value::as_str)
            .map_or_else(|| format!("#{i}"), str::to_string);
        let flows = plan
            .get("flows")
            .and_then(Value::as_array)
            .into_iter()
            .flatten();
        for (f, flow) in flows.enumerate() {
            for list in ["request", "response"] {
                let policies = flow
                    .get(list)
                    .and_then(Value::as_array)
                    .into_iter()
                    .flatten();
                for (j, p) in policies.enumerate() {
                    for k in ["redis_password", "sentinel_password"] {
                        let Some(v) = p.get("config").and_then(|c| c.get(k)) else {
                            continue;
                        };
                        let reference = v.as_str().is_some_and(|s| {
                            s.len() > "$secret://".len() && s.starts_with("$secret://")
                        });
                        if !reference {
                            errors.push(format!(
                                "plans {name}: flows[{f}].{list}[{j}]: {k} must be a secret reference"
                            ));
                        }
                    }
                }
            }
        }
    }
    errors
}

/// Every policy setting of the plans, for the secret resolver.
pub fn for_each_conf(plans: Option<&mut Vec<Value>>, f: &mut impl FnMut(&mut Value)) {
    for plan in plans.into_iter().flatten() {
        let Some(flows) = plan.get_mut("flows").and_then(Value::as_array_mut) else {
            continue;
        };
        for flow in flows {
            for list in ["request", "response"] {
                let Some(policies) = flow.get_mut(list).and_then(Value::as_array_mut) else {
                    continue;
                };
                for p in policies {
                    if let Some(c) = p.get_mut("config") {
                        f(c);
                    }
                }
            }
        }
    }
}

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

    #[test]
    fn responses_reverse_the_flows_but_not_their_lists() {
        let rewrite = |id: &str| json!({"id":id,"name":"response-rewrite","config":{"headers":{"set":{"x-winner":id}}}});
        let k = with_flows(
            json!([
                flow(
                    "outer",
                    json!([]),
                    json!([]),
                    json!([]),
                    json!([rewrite("first"), rewrite("last")])
                ),
                flow(
                    "inner",
                    json!([]),
                    json!([]),
                    json!([]),
                    json!([rewrite("middle")])
                )
            ]),
            json!([]),
        );
        let (status, mut ctx) = call(
            &compiled(&k, json!({})),
            "GET",
            "/orders/1",
            Some(KEY),
            "10.0.0.1",
        );
        assert_eq!(status, 0);
        let mut resp = crate::plugins::ResponseHeader::build(200, None).unwrap();
        testutil::block_on(crate::pipeline::header_filters(
            &testutil::Req::get("/orders/1").info(),
            &mut resp,
            &mut ctx,
        ));
        assert_eq!(resp.headers["x-winner"], "last");
    }

    #[test]
    fn a_refusal_stops_the_request_list_before_later_rewrites() {
        let k = with_flows(
            json!([flow(
                "f",
                json!([]),
                json!([]),
                json!([
                    {"id":"deny","name":"ip-restriction","config":{"blacklist":["10.0.0.1"]}},
                    {"id":"later","name":"proxy-rewrite","config":{"headers":{"x-later":"yes"}}}
                ]),
                json!([])
            )]),
            json!([]),
        );
        let (status, ctx) = call(
            &compiled(&k, json!({})),
            "GET",
            "/orders/1",
            Some(KEY),
            "10.0.0.1",
        );
        assert_eq!(status, 403);
        assert!(ctx.set_headers.is_empty(), "{:?}", ctx.set_headers);
    }

    #[test]
    fn plan_header_changes_observe_the_published_order() {
        let k = with_flows(
            json!([flow(
                "f",
                json!([]),
                json!([]),
                json!([
                    {"id":"set","name":"proxy-rewrite","config":{"headers":{"set":{"X-Test":"first"},"add":{"X-Test":"second"}}}},
                    {"id":"clear","name":"proxy-rewrite","config":{"headers":{"remove":["x-test"]}}}
                ]),
                json!([])
            )]),
            json!([]),
        );
        let (status, ctx) = call(
            &compiled(&k, json!({})),
            "GET",
            "/orders/1",
            Some(KEY),
            "10.0.0.1",
        );
        assert_eq!(status, 0);
        assert!(ctx.remove_headers.iter().any(|k| k == "x-test"));
        assert!(ctx.set_headers.is_empty() && ctx.add_headers.is_empty());
    }

    #[test]
    fn plan_headers_cannot_discard_an_instruction_or_replace_the_consumer() {
        for headers in [
            json!({"set":{"x-test":"ok"},"x-ignored":"lost"}),
            json!({"remove":["bad name"]}),
            json!({"set":{"X-Consumer-Username":"other"}}),
            json!({"add":{"apikey":"other"}}),
        ] {
            let k = with_flows(
                json!([flow(
                    "f",
                    json!([]),
                    json!([]),
                    json!([
                        {"id":"p","name":"proxy-rewrite","config":{"headers":headers}}
                    ]),
                    json!([])
                )]),
                json!([]),
            );
            assert!(!compiled(&k, json!({})).access.ready(), "{headers}");
        }
    }

    #[test]
    fn plan_ids_include_filters_and_nested_rules() {
        for id in ["mandatory", "nested"] {
            let mut k = with_flows(
                json!([flow(
                    id,
                    json!([]),
                    json!([]),
                    json!([
                        {"id":"p","name":"resource-filtering","config":{"mode":"allow","rules":[{"id":"nested","paths":["/*"]}]}}
                    ]),
                    json!([])
                )]),
                json!([]),
            );
            k.plans[0]["filter"] =
                json!({"mode":"allow","rules":[{"id":"mandatory","paths":["/*"]}]});
            assert!(!compiled(&k, json!({})).access.ready(), "{id}");
        }
    }

    #[test]
    fn an_applicable_authentication_must_not_replace_a_plan_decision() {
        for global in [true, false] {
            let mut snapshot = snapshot_of(&kinds(), route(json!({})));
            let auth = json!([{"id":"competing","plugins":{"key-auth":{}}}]);
            if global {
                snapshot.global_rules = serde_json::from_value(auth).unwrap();
            } else {
                snapshot.platform_flows = serde_json::from_value(auth).unwrap();
            }
            let c = crate::engine::compile(&snapshot, 1);
            leased(&c.access);
            assert_eq!(call(&c, "GET", "/orders/1", Some(KEY), "10.0.0.1").0, 503);
        }
    }

    #[test]
    fn an_unknown_setting_never_silently_changes_a_plan_policy() {
        let mut p = limit("quota", 1);
        p["config"]["window_typ"] = json!("sliding");
        let k = with_flows(
            json!([flow("f", json!([]), json!([]), json!([p]), json!([]))]),
            json!([]),
        );
        assert!(!compiled(&k, json!({})).access.ready());
    }

    fn check_counter_scope(policy: Value) {
        let flows = json!([
            flow("main", json!([]), json!([]), json!([policy]), json!([])),
            flow("other", json!(["HEAD"]), json!([]), json!([]), json!([]))
        ]);
        let mut k = with_flows(flows.clone(), flows);
        let c = compiled(&k, json!({}));
        let get = |c: &crate::engine::Compiled, key: Option<&str>, ip: &str| {
            call(c, "GET", "/orders/1", key, ip).0
        };
        let a = "10.0.0.1";
        let b = "10.0.0.2";
        assert_eq!(get(&c, Some(KEY), a), 0);
        assert_eq!(get(&c, None, a), 0);
        let rotated = "fixture-rotated";
        k.access[0]["keys"][0]["verifier"] = json!(crate::plans::verifier_of(rotated));
        for plan in &mut k.plans[..2] {
            plan["flows"].as_array_mut().unwrap().reverse();
        }
        let next = compiled(&k, json!({}));
        assert_eq!(get(&next, Some(rotated), b), 429, "same subscription");
        assert_eq!(get(&next, Some(KEY2), a), 0, "second application");
        assert_eq!(get(&next, None, a), 429, "same address");
        assert_eq!(get(&next, None, b), 0, "different address");
        let mut snapshot = snapshot_of(&k, route(json!({})));
        snapshot.access_environment = "other-environment".into();
        let other = crate::engine::compile(&snapshot, 1);
        leased(&other.access);
        assert_eq!(get(&other, Some(rotated), a), 0, "different environment");
        assert_eq!(get(&other, None, a), 0);
    }

    #[test]
    fn both_local_limiters_keep_their_scope_across_rotation_and_reordering() {
        check_counter_scope(limit("quota", 1));
        check_counter_scope(
            json!({"id":"rate","name":"limit-req","config":{"rate":0.01,"burst":0,"rejected_code":429}}),
        );
    }

    #[test]
    fn redis_receives_the_same_scope_across_rotation_and_reordering() {
        let counts = std::sync::Mutex::new(std::collections::HashMap::<String, u64>::new());
        let (host, port, seen) = crate::redis::fake::server(move |cmd| match cmd[0].as_str() {
            "EVALSHA" => "-NOSCRIPT No matching script.\r\n".into(),
            "EVAL" => {
                let mut locked = counts.lock().unwrap();
                let n = locked.entry(cmd[3].clone()).or_default();
                *n += 1;
                format!("*2\r\n:{n}\r\n:59000\r\n")
            }
            _ => "-ERR unexpected command\r\n".into(),
        });
        check_counter_scope(
            json!({"id":"quota","name":"limit-count","config":{"count":1,"time_window":60,
            "rejected_code":429,"policy":"redis","redis_host":host,"redis_port":port}}),
        );
        let sent = seen.lock().unwrap();
        let keys: Vec<_> = sent
            .iter()
            .filter(|v| v[0] == "EVAL")
            .map(|v| &v[3])
            .collect();
        assert_eq!(keys.len(), 8);
        assert!(keys[0].contains(&format!("plan:{ENV}:{API}:{GOLD}:quota:")));
        assert!(keys[0].ends_with(SUB));
        assert!(keys[1].contains(&format!("plan:{ENV}:{API}:{FREE}:quota:")));
        assert!(keys[1].ends_with("10.0.0.1"));
    }

    #[test]
    fn an_unresolved_plan_password_does_not_confirm_the_set() {
        let mut p = limit("quota", 1);
        p["config"]["policy"] = json!("redis");
        p["config"]["redis_host"] = json!("127.0.0.1");
        p["config"]["redis_password"] = json!("$secret://vault/test/missing");
        let k = with_flows(
            json!([flow("f", json!([]), json!([]), json!([p]), json!([]))]),
            json!([]),
        );
        let c = compiled(&k, json!({}));
        assert!(!c.access.ready());
        assert!(c.warnings.iter().all(|w| !w.contains("missing")));
    }

    #[test]
    fn a_plan_window_must_fit_the_native_timer() {
        for kind in ["fixed", "sliding"] {
            let mut p = limit("quota", 1);
            p["config"]["window_type"] = json!(kind);
            p["config"]["time_window"] = json!(u64::MAX);
            let k = with_flows(
                json!([flow("f", json!([]), json!([]), json!([p]), json!([]))]),
                json!([]),
            );
            assert!(!compiled(&k, json!({})).access.ready(), "{kind}");
        }
    }
}
