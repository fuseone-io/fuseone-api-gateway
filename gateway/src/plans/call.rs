// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The decision for a call to a route bound to an adhered API (contract,
//! section 6), taken right after the route is matched and before the WAF,
//! any plugin or any log: the credential is removed from the request
//! first, whatever the decision.

use crate::plans::{Access, PlanState, Security, UpstreamAuthorization};
use crate::plugins::{Consumer, PluginCtx, Reply};
use pingora::http::RequestHeader;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::sync::Arc;
use uuid::Uuid;

/// The API deployment a published route belongs to (`plan_binding`).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Binding {
    pub api_id: Uuid,
    pub deployment_id: Uuid,
    pub deployment_revision: i64,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct BindingDoc {
    api_id: Uuid,
    deployment_id: Uuid,
    deployment_revision: i64,
}

impl Binding {
    /// The binding of a route as written, if it has one.
    pub fn of(route: Option<&Value>) -> Result<Option<Binding>, String> {
        let Some(v) = route.and_then(|r| r.get("plan_binding")) else {
            return Ok(None);
        };
        let bad = || "plan_binding: not a binding of an API deployment".to_string();
        let d = BindingDoc::deserialize(v).map_err(|_| bad())?;
        if d.api_id.is_nil() || d.deployment_id.is_nil() || d.deployment_revision <= 0 {
            return Err(bad());
        }
        Ok(Some(Binding {
            api_id: d.api_id,
            deployment_id: d.deployment_id,
            deployment_revision: d.deployment_revision,
        }))
    }
}

/// The plan a call was admitted under, at its revision, and its
/// subscription and application (none on a keyless plan).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Selection {
    pub api: Uuid,
    pub plan: Uuid,
    pub plan_revision: i64,
    pub subscription: Option<Uuid>,
    pub application: Option<Uuid>,
}

/// A refused call: what it answers, and why as an internal code (never
/// told to the client), with the selection made before the refusal, if
/// any: its plan, subscription and application go to the decision log.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Refusal {
    pub status: u16,
    pub reason: &'static str,
    pub selected: Option<Selection>,
}

impl Refusal {
    fn of(status: u16, reason: &'static str) -> Gate {
        Gate::Refused(Refusal {
            status,
            reason,
            selected: None,
        })
    }
}

#[derive(Debug)]
pub enum Gate {
    /// A valid CORS preflight: answered by the route's CORS policy, never
    /// proxied.
    Preflight,
    Selected(Selection),
    Refused(Refusal),
}

/// What the gateway records of a decision (proposal, section 6): its kind
/// and reason, the opaque IDs and the revisions it was taken on. It holds
/// no credential. The environment labels the metric only.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct Decision {
    /// `allow`, `deny_auth`, `deny_filter`, `deny_closed`, `unavailable`
    /// or `preflight`.
    pub decision: &'static str,
    pub reason: &'static str,
    pub api_id: Option<Uuid>,
    pub plan_id: Option<Uuid>,
    pub plan_revision: Option<i64>,
    pub subscription_id: Option<Uuid>,
    pub application_id: Option<Uuid>,
    /// The access generation of the snapshot that decided.
    pub access_revision: Option<u64>,
    #[serde(skip)]
    pub environment: String,
}

impl Decision {
    fn base(
        access: &Access,
        api: Option<Uuid>,
        decision: &'static str,
        reason: &'static str,
    ) -> Self {
        Decision {
            decision,
            reason,
            api_id: api,
            plan_id: None,
            plan_revision: None,
            subscription_id: None,
            application_id: None,
            access_revision: access.pair().map(|p| p.generation),
            environment: access.environment().to_string(),
        }
    }

    /// The decision `g` on a call to a route bound by `b`.
    pub fn of(access: &Access, b: &Binding, g: &Gate) -> Decision {
        match g {
            Gate::Preflight => Self::base(access, Some(b.api_id), "preflight", "cors"),
            Gate::Selected(s) => Decision {
                plan_id: Some(s.plan),
                plan_revision: Some(s.plan_revision),
                subscription_id: s.subscription,
                application_id: s.application,
                ..Self::base(
                    access,
                    Some(s.api),
                    "allow",
                    if s.subscription.is_some() {
                        "key"
                    } else {
                        "keyless"
                    },
                )
            },
            Gate::Refused(r) => {
                let decision = match (r.status, r.reason) {
                    (400 | 401, _) => "deny_auth",
                    (403, "no_plans") => "deny_closed",
                    (403, _) => "deny_filter",
                    _ => "unavailable",
                };
                let s = r.selected;
                Decision {
                    plan_id: s.map(|s| s.plan),
                    plan_revision: s.map(|s| s.plan_revision),
                    subscription_id: s.and_then(|s| s.subscription),
                    application_id: s.and_then(|s| s.application),
                    ..Self::base(access, Some(b.api_id), decision, r.reason)
                }
            }
        }
    }

    /// A call to a bound route that no decision could be taken on.
    pub fn unavailable(access: &Access, b: Option<&Binding>, reason: &'static str) -> Decision {
        Self::base(access, b.map(|b| b.api_id), "unavailable", reason)
    }

    /// As the access log keeps it.
    pub fn json(&self) -> String {
        serde_json::to_string(self).unwrap_or_default()
    }

    /// Counts it, by environment, API, plan and decision: never by
    /// application or subscription, which are unbounded.
    pub fn count(&self) {
        let id = |u: Option<Uuid>| u.map(|u| u.to_string()).unwrap_or_default();
        crate::metrics::metrics()
            .plan_decisions
            .with_label_values(&[
                self.environment.as_str(),
                &id(self.api_id),
                &id(self.plan_id),
                self.decision,
            ])
            .inc();
    }
}

/// What a refusal answers: generic, never naming the credential.
pub fn reply(status: u16) -> Reply {
    match status {
        400 => Reply::message(400, "Invalid credential source"),
        401 => Reply::message(401, "Unauthorized"),
        403 => Reply::message(403, "Forbidden"),
        s => Reply::status_page(s),
    }
}

/// Takes the selection into the request: the subscription is the consumer
/// (no personal data), which scopes the plan's counters.
pub fn admit(ctx: &mut PluginCtx, s: Selection) {
    if let Some(sub) = s.subscription {
        ctx.identify_consumer(Arc::new(Consumer::new(&sub.to_string())));
    }
    ctx.plan = Some(s);
}

fn is_bearer(v: &str) -> bool {
    let v = v.trim_start().as_bytes();
    v.len() >= 6
        && v[..6].eq_ignore_ascii_case(b"bearer")
        && (v.len() == 6 || v[6] == b' ' || v[6] == b'\t')
}

/// Removes the query arguments named `names`; returns how many there were,
/// with their decoded values.
fn take_query(req: &mut RequestHeader, names: &[&str]) -> Vec<String> {
    let Some(query) = req.uri.query() else {
        return Vec::new();
    };
    let mut taken = Vec::new();
    let kept: Vec<&str> = query
        .split('&')
        .filter(|pair| {
            let decoded = url::form_urlencoded::parse(pair.as_bytes()).next();
            match decoded {
                Some((k, v)) if names.contains(&k.as_ref()) => {
                    taken.push(v.into_owned());
                    false
                }
                _ => true,
            }
        })
        .collect();
    if taken.is_empty() {
        return taken;
    }
    let mut pq = req.uri.path().to_string();
    let rest = kept.join("&");
    if !rest.is_empty() {
        pq.push('?');
        pq.push_str(&rest);
    }
    let mut parts = req.uri.clone().into_parts();
    match pq.parse() {
        Ok(p) => parts.path_and_query = Some(p),
        Err(_) => parts.path_and_query = Some(http::uri::PathAndQuery::from_static("/")),
    }
    if let Ok(uri) = http::Uri::from_parts(parts) {
        req.set_uri(uri);
    }
    taken
}

/// A malformed binding has no authoritative source. Strip the P1
/// defaults before rejecting, including percent-encoded query names.
pub(crate) fn strip_defaults(req: &mut RequestHeader) {
    take_query(req, &["apikey"]);
    req.remove_header("apikey");
    req.remove_header(&http::header::AUTHORIZATION);
}

fn preflight(req: &RequestHeader) -> bool {
    if req.method != http::Method::OPTIONS {
        return false;
    }
    let single = |name| {
        let mut fields = req.headers.get_all(name).iter();
        let value = fields.next()?.to_str().ok()?.trim();
        (!value.is_empty() && fields.next().is_none()).then_some(value)
    };
    let Some(method) = single(http::header::ACCESS_CONTROL_REQUEST_METHOD) else {
        return false;
    };
    if http::Method::from_bytes(method.as_bytes()).is_err() {
        return false;
    }
    let Some(origin) = single(http::header::ORIGIN) else {
        return false;
    };
    // A serialized origin is "null" or a scheme and authority only.
    if origin == "null" {
        return true;
    }
    let Some((_, authority)) = origin.split_once("://") else {
        return false;
    };
    !authority.contains(['/', '?', '#', '@', '\\'])
        && !authority.ends_with(':')
        && url::Url::parse(origin).is_ok_and(|u| u.has_host())
}

/// Decides a call to a route bound by `b` (contract, section 6). The
/// credential is removed from `req` first, whatever the decision: the WAF,
/// the plugins, the logs and the upstream never see it.
pub fn gate(
    access: &Access,
    b: &Binding,
    req: &mut RequestHeader,
    path: &str,
    now_ms: i64,
) -> Gate {
    let set = match access.state() {
        PlanState::Ready(set) => Some(set),
        _ => None,
    };
    let manifest = set.and_then(|s| s.manifest(&b.api_id));
    // Without a manifest the source is not known: remove the defaults.
    let key_header = manifest.map_or("apikey", |m| m.key_header.as_str());
    let reserved =
        manifest.is_none_or(|m| m.upstream_authorization == UpstreamAuthorization::Reserved);
    let header_keys: Vec<Option<String>> = req
        .headers
        .get_all(key_header)
        .iter()
        .map(|v| v.to_str().ok().map(str::to_string))
        .collect();
    let previous: Vec<String> = manifest.map_or_else(Vec::new, |m| m.previous_key_headers.clone());
    let came_previous = previous
        .iter()
        .any(|h| req.headers.contains_key(h.as_str()));
    let bearer = req
        .headers
        .get_all(http::header::AUTHORIZATION)
        .iter()
        .any(|v| is_bearer(&String::from_utf8_lossy(v.as_bytes())));
    let key_query = manifest.and_then(|m| m.key_query.as_deref());
    let query_keys = take_query(req, &[key_query.unwrap_or(key_header)]);
    req.remove_header(key_header);
    for h in &previous {
        req.remove_header(h.as_str());
    }
    if reserved {
        req.remove_header(&http::header::AUTHORIZATION);
    }

    if preflight(req) {
        return Gate::Preflight;
    }
    // 1: nothing protected is served without a whole set and a lease.
    let Some(set) = set else {
        return Refusal::of(503, "no_plan_set");
    };
    let Some(m) = manifest else {
        return Refusal::of(503, "no_manifest");
    };
    if !access.admits_at(now_ms) {
        return Refusal::of(503, "no_lease");
    }
    if m.deployment_id != b.deployment_id || m.deployment_revision != b.deployment_revision {
        return Refusal::of(503, "other_deployment");
    }
    // 2: a deliberate closure.
    if m.plans.is_empty() {
        return Refusal::of(403, "no_plans");
    }
    // 3: an ambiguous or forbidden source never selects keyless.
    let query_taken = key_query.is_some() && query_keys.len() == 1 && header_keys.is_empty();
    if header_keys.len() > 1
        || (!query_keys.is_empty() && !query_taken)
        || came_previous
        || (reserved && bearer)
    {
        return Refusal::of(400, "ambiguous_source");
    }
    let presented = if query_taken {
        Some(Some(query_keys[0].clone()))
    } else {
        header_keys.into_iter().next()
    };
    // 4: the key, or the keyless plan.
    let selection = match presented {
        Some(token) => {
            let entry = token
                .filter(|t| !t.is_empty())
                .and_then(|t| set.key(&t).cloned());
            match entry {
                Some(e)
                    if e.api == b.api_id
                        && m.plans.iter().any(|r| r.plan_id == e.plan)
                        && now_ms >= e.not_before_ms
                        && e.not_after_ms.is_none_or(|end| now_ms < end) =>
                {
                    Selection {
                        api: b.api_id,
                        plan: e.plan,
                        plan_revision: set.plan(&e.plan).map_or(0, |p| p.revision),
                        subscription: Some(e.subscription),
                        application: Some(e.application),
                    }
                }
                _ => return Refusal::of(401, "invalid_key"),
            }
        }
        None => {
            let keyless = m.plans.iter().find(|r| {
                set.plan(&r.plan_id)
                    .is_some_and(|p| p.security == Security::Keyless)
            });
            match keyless {
                Some(r) => Selection {
                    api: b.api_id,
                    plan: r.plan_id,
                    plan_revision: set.plan(&r.plan_id).map_or(r.revision, |p| p.revision),
                    subscription: None,
                    application: None,
                },
                None => return Refusal::of(401, "missing_key"),
            }
        }
    };
    // 5: the mandatory filters, of the API and of the plan.
    let method = req.method.as_str();
    let refused = if set
        .api_filter(&b.api_id)
        .is_some_and(|f| f.refuses(method, path))
    {
        Some("api_filter")
    } else if set
        .compiled(&selection.plan)
        .and_then(|p| p.filter.as_ref())
        .is_some_and(|f| f.refuses(method, path))
    {
        Some("plan_filter")
    } else {
        None
    };
    if let Some(reason) = refused {
        return Gate::Refused(Refusal {
            status: 403,
            reason,
            selected: Some(selection),
        });
    }
    Gate::Selected(selection)
}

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
            Gate::Refused(r) => r.status,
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

    fn decision(a: &Access, r: &mut RequestHeader) -> Decision {
        let path = r.uri.path().to_string();
        let g = gate(a, &binding(), r, &path, wall_ms());
        Decision::of(a, &binding(), &g)
    }

    fn kind(d: &Decision) -> (&'static str, &'static str) {
        (d.decision, d.reason)
    }

    #[test]
    fn each_decision_names_its_kind_and_its_reason() {
        let a = access_of(&kinds());
        assert_eq!(
            kind(&decision(&a, &mut with_key(KEY))),
            ("unavailable", "no_lease")
        );
        let mut broken = kinds();
        broken.plans.remove(0);
        let mut warnings = Vec::new();
        let b = Access::compile(&snapshot_of(&broken, json!([])), &mut warnings);
        assert_eq!(
            kind(&decision(&b, &mut with_key(KEY))),
            ("unavailable", "no_plan_set")
        );

        leased(&a);
        let mut other = binding();
        other.api_id = uuid("00000000-0000-4000-8000-0000000000a9");
        let mut r = with_key(KEY);
        let g = gate(&a, &other, &mut r, "/orders/1", wall_ms());
        assert_eq!(
            kind(&Decision::of(&a, &other, &g)),
            ("unavailable", "no_manifest")
        );
        let mut other = binding();
        other.deployment_revision = 6;
        let mut r = with_key(KEY);
        let g = gate(&a, &other, &mut r, "/orders/1", wall_ms());
        assert_eq!(
            kind(&Decision::of(&a, &other, &g)),
            ("unavailable", "other_deployment")
        );

        for (name, mut r, want) in [
            (
                "two key headers",
                request("GET", "/orders/1", &[("apikey", KEY), ("apikey", KEY2)]),
                ("deny_auth", "ambiguous_source"),
            ),
            (
                "unknown key",
                with_key("fo_nobody"),
                ("deny_auth", "invalid_key"),
            ),
            (
                "key of another API",
                with_key(OTHER_KEY),
                ("deny_auth", "invalid_key"),
            ),
            (
                "no key, keyless",
                request("GET", "/orders/1", &[]),
                ("allow", "keyless"),
            ),
            ("key", with_key(KEY), ("allow", "key")),
        ] {
            assert_eq!(kind(&decision(&a, &mut r)), want, "{name}");
        }

        let mut k = kinds();
        k.manifests[0]["plans"] = json!([{"plan_id": GOLD, "revision": 1}]);
        k.plans.retain(|p| p["id"] != FREE);
        let only_gold = access_of(&k);
        leased(&only_gold);
        assert_eq!(
            kind(&decision(&only_gold, &mut request("GET", "/orders/1", &[]))),
            ("deny_auth", "missing_key")
        );

        let mut k = kinds();
        k.manifests[0]["plans"] = json!([]);
        k.plans.retain(|p| p["api_id"] != API);
        k.access.retain(|a| a["api_id"] != API);
        let closed = access_of(&k);
        leased(&closed);
        assert_eq!(
            kind(&decision(&closed, &mut with_key(KEY))),
            ("deny_closed", "no_plans")
        );

        let deny = json!({"mode": "deny", "rules": [{"id": "r1", "methods": ["GET"], "paths": ["/orders/*"]}]});
        let mut k = kinds();
        k.manifests[0]["filter"] = deny.clone();
        let api_filtered = access_of(&k);
        leased(&api_filtered);
        let d = decision(&api_filtered, &mut with_key(KEY));
        assert_eq!(kind(&d), ("deny_filter", "api_filter"));
        let mut k = kinds();
        k.plans[0]["filter"] = deny;
        let plan_filtered = access_of(&k);
        leased(&plan_filtered);
        let d = decision(&plan_filtered, &mut with_key(KEY));
        assert_eq!(kind(&d), ("deny_filter", "plan_filter"));
        assert_eq!(
            d.plan_id,
            Some(uuid(GOLD)),
            "the plan the filter belongs to"
        );

        let mut pre = request(
            "OPTIONS",
            "/orders/1",
            &[
                ("origin", "https://app.example"),
                ("access-control-request-method", "GET"),
            ],
        );
        assert_eq!(kind(&decision(&a, &mut pre)), ("preflight", "cors"));

        let d = Decision::unavailable(&a, None, "invalid_binding");
        assert_eq!(kind(&d), ("unavailable", "invalid_binding"));
        assert_eq!((d.api_id, d.plan_id), (None, None));
    }

    #[test]
    fn an_admitted_call_is_logged_by_ids_and_revisions() {
        let a = access_of(&kinds());
        leased(&a);
        let d = decision(&a, &mut with_key(KEY));
        assert_eq!(d.environment, ENV);
        let logged: Value = serde_json::from_str(&d.json()).unwrap();
        assert_eq!(
            logged,
            json!({
                "decision": "allow",
                "reason": "key",
                "api_id": API,
                "plan_id": GOLD,
                "plan_revision": 1,
                "subscription_id": SUB,
                "application_id": "00000000-0000-4000-8000-0000000000d1",
                "access_revision": 3,
            })
        );
        let keyless: Value =
            serde_json::from_str(&decision(&a, &mut request("GET", "/orders/1", &[])).json())
                .unwrap();
        assert_eq!(keyless["plan_id"], json!(FREE));
        assert_eq!(keyless["subscription_id"], Value::Null);
        assert_eq!(keyless["application_id"], Value::Null);
    }

    #[test]
    fn review_p1_api_filter_logs_the_selected_ids() {
        review_filter_log("api");
    }

    #[test]
    fn review_p1_plan_filter_logs_the_selected_ids() {
        review_filter_log("plan");
    }

    fn review_filter_log(layer: &str) {
        let mut k = kinds();
        let deny =
            json!({"mode":"deny","rules":[{"id":"r1","methods":["GET"],"paths":["/orders/*"]}]});
        if layer == "api" {
            k.manifests[0]["filter"] = deny;
        } else {
            k.plans[0]["filter"] = deny;
        }
        let a = access_of(&k);
        leased(&a);
        let d = decision(&a, &mut with_key(KEY));
        assert_eq!(d.decision, "deny_filter");
        assert_eq!(d.reason, format!("{layer}_filter"));
        assert!(!d.json().contains(KEY));
        let log: Value = serde_json::from_str(&d.json()).unwrap();
        assert_eq!(log["plan_id"], json!(GOLD));
        assert_eq!(log["plan_revision"], json!(1));
        assert_eq!(
            (&log["subscription_id"], &log["application_id"]),
            (&json!(SUB), &json!("00000000-0000-4000-8000-0000000000d1")),
            "{layer} filter"
        );
    }

    #[test]
    fn a_decision_never_carries_the_credential() {
        let a = access_of(&kinds());
        leased(&a);
        for key in [KEY, "fo_nobody", OTHER_KEY, LATE_KEY] {
            let d = decision(&a, &mut with_key(key));
            assert!(!d.json().contains(key), "{key}: {}", d.json());
            assert!(!format!("{d:?}").contains(key), "{key}: {d:?}");
        }
        let mut r = request("GET", "/orders/1", &[("apikey", KEY), ("apikey", KEY2)]);
        let d = decision(&a, &mut r);
        assert!(!d.json().contains(KEY) && !d.json().contains(KEY2));
    }

    #[test]
    fn decisions_are_counted_by_environment_api_plan_and_decision_only() {
        let a = access_of(&kinds());
        leased(&a);
        let series = || {
            crate::metrics::metrics()
                .plan_decisions
                .with_label_values(&[ENV, API, GOLD, "allow"])
                .get()
        };
        let before = series();
        // two subscriptions of one plan: one series
        decision(&a, &mut with_key(KEY)).count();
        decision(&a, &mut with_key(KEY2)).count();
        assert_eq!(series(), before + 2);
        decision(&a, &mut with_key("fo_nobody")).count();
        let refused = crate::metrics::metrics()
            .plan_decisions
            .with_label_values(&[ENV, API, "", "deny_auth"])
            .get();
        assert!(refused >= 1);

        let text = prometheus::TextEncoder::new()
            .encode_to_string(&prometheus::gather())
            .unwrap();
        let lines: Vec<&str> = text
            .lines()
            .filter(|l| l.starts_with("fuseone_gw_plan_decisions_total{"))
            .collect();
        assert!(!lines.is_empty());
        for line in lines {
            let labels = &line[line.find('{').unwrap() + 1..line.rfind('}').unwrap()];
            let mut names: Vec<&str> = labels
                .split("\",")
                .map(|kv| kv.split('=').next().unwrap())
                .collect();
            names.sort();
            assert_eq!(names, ["api", "decision", "environment", "plan"], "{line}");
            for id in [SUB, SUB2, "00000000-0000-4000-8000-0000000000d1"] {
                assert!(
                    !line.contains(id),
                    "a subscription or application as label: {line}"
                );
            }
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

    #[test]
    fn only_one_origin_and_one_requested_method_make_a_preflight() {
        let idle = access_of(&kinds());
        for (origin, method) in [
            ("", "GET"),
            ("https://app", ""),
            ("https://app", "GET, POST"),
            ("bad origin", "GET"),
            ("https://app/path", "GET"),
        ] {
            let mut r = request(
                "OPTIONS",
                "/orders/1",
                &[
                    ("origin", origin),
                    ("access-control-request-method", method),
                ],
            );
            assert_eq!(status(&decide(&idle, &mut r)), 503, "{origin:?} {method:?}");
        }
        for extra in [
            ("origin", "https://app"),
            ("access-control-request-method", "POST"),
        ] {
            let mut r = request(
                "OPTIONS",
                "/orders/1",
                &[
                    ("origin", "https://app"),
                    ("access-control-request-method", "GET"),
                    extra,
                ],
            );
            assert_eq!(status(&decide(&idle, &mut r)), 503);
        }
        for origin in ["null", "https://app:443", "http://[::1]:8000"] {
            let mut r = request(
                "OPTIONS",
                "/orders/1",
                &[
                    ("origin", origin),
                    ("access-control-request-method", "PATCH"),
                ],
            );
            assert!(matches!(decide(&idle, &mut r), Gate::Preflight));
        }
    }

    #[test]
    fn authorization_values_are_all_checked_or_all_passed_through() {
        for mode in ["reserved", "passthrough"] {
            let mut k = kinds();
            k.manifests[0]["upstream_authorization"] = json!(mode);
            let a = access_of(&k);
            leased(&a);
            for (values, bearer) in [
                (vec![""], false),
                (vec!["Basic test", ""], false),
                (vec!["Basic test", "bEaReR token"], true),
                (vec!["Bearer", "Basic test"], true),
            ] {
                let headers: Vec<_> = values.iter().map(|v| ("authorization", *v)).collect();
                let mut r = request("GET", "/orders/1", &headers);
                assert_eq!(
                    status(&decide(&a, &mut r)),
                    if mode == "reserved" && bearer {
                        400
                    } else {
                        200
                    }
                );
                let left: Vec<_> = r
                    .headers
                    .get_all("authorization")
                    .iter()
                    .map(|v| v.to_str().unwrap())
                    .collect();
                assert_eq!(left, if mode == "reserved" { vec![] } else { values });
            }
        }
    }
}
