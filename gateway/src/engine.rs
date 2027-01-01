// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Compiles a configuration snapshot into what the request path uses: the
//! router, each route's plugin chain and balancer, and the consumer index.

use crate::config::{PluginSet, Snapshot};
use crate::lb::Balancer;
use crate::plugins::{self, BuildError, Consumer, Consumers, PluginRef, AUTH_PLUGINS};
use crate::router::{RouteSpec, Router};
use crate::tls::CertStore;
use serde_json::{Map, Value};
use std::collections::HashMap;
use std::sync::Arc;

/// Plugins that answer in place of an upstream: routes with one of them
/// need none.
const AI_ORIGINS: &[&str] = &["ai-proxy", "ai-proxy-multi"];

/// Conditions on the request beyond host, URI and method.
#[derive(Debug, Default)]
pub struct RouteMatch {
    pub vars: Option<crate::expr::Expr>,
    pub remote_addrs: Option<crate::ipmatch::IpMatcher>,
}

/// What the tracing plugins tell about a route.
#[derive(Debug, Default)]
pub struct RouteMeta {
    pub name: Option<String>,
    pub service_name: Option<String>,
    pub uris: Vec<String>,
    /// The route and its service as written, without their upstream (opa's
    /// `with_route` and `with_service`).
    pub route: Option<Arc<Value>>,
    pub service: Option<Arc<Value>>,
}

/// `raw` without its `upstream`, as opa hands a route or service to the policy.
fn without_upstream(raw: Option<&Arc<Value>>) -> Option<Arc<Value>> {
    raw.map(|v| {
        let mut v = (**v).clone();
        if let Some(o) = v.as_object_mut() {
            o.remove("upstream");
        }
        Arc::new(v)
    })
}

pub struct CompiledRoute {
    pub id: String,
    pub meta: Arc<RouteMeta>,
    /// `vars` and `remote_addrs`; candidates that fail them are skipped.
    pub matcher: RouteMatch,
    pub service_id: Option<String>,
    /// Route, plugin config and service plugins merged, by descending priority.
    pub plugins: Vec<PluginRef>,
    pub balancer: Option<Arc<Balancer>>,
    /// Request body bytes to read before the plugins run, when a plugin that
    /// may run for this route reads the body.
    pub body_limit: Option<usize>,
    /// The WAF profile naming the route, else its service.
    pub waf: Option<Arc<crate::waf::Waf>>,
    /// Its `vars` use the GraphQL variables: a request whose operation is
    /// in its body has the body read before the route is matched.
    pub graphql: bool,
    /// The GraphQL variables are used by it or by a plugin that may run for
    /// it: such a request has its body read before the plugins run.
    pub graphql_body: bool,
    /// Whether a WebSocket upgrade is passed on: the route's
    /// `enable_websocket`, else its service's. Otherwise the upstream gets
    /// the request without `Upgrade`, as from APISIX.
    pub websocket: bool,
    /// Set when the route cannot be served safely. The route stays in the
    /// router and answers 503, so its traffic never falls through to a
    /// broader route that lacks its plugins.
    pub error: Option<String>,
    /// The API deployment the route belongs to: its calls are decided by
    /// the plans of that API before any plugin runs.
    pub plan: Option<crate::plans::call::Binding>,
    /// A malformed binding still requires a protected refusal.
    pub invalid_binding: bool,
}

impl CompiledRoute {
    /// Whether the request meets the route's `vars` and `remote_addrs`.
    pub fn accepts(
        &self,
        req: &crate::plugins::RequestInfo,
        ctx: &crate::plugins::PluginCtx,
    ) -> bool {
        // A route that cannot be served safely keeps its traffic (and answers 503).
        if self.error.is_some() {
            return true;
        }
        if let Some(m) = &self.matcher.remote_addrs {
            if !m.matches(ctx.client_ip(req)) {
                return false;
            }
        }
        match &self.matcher.vars {
            Some(e) => crate::vars::matches(e, req, ctx),
            None => true,
        }
    }
}

/// A platform flow, ready to run (see [`crate::config::PlatformFlow`]).
pub struct CompiledFlow {
    pub id: String,
    /// Runs after the route's plugins instead of before.
    pub post: bool,
    /// Hosts, URIs and methods; `None` when the flow sets none.
    pub router: Option<Router>,
    pub vars: Option<crate::expr::Expr>,
    /// By descending priority.
    pub plugins: Vec<PluginRef>,
    /// Set when the flow cannot be built: requests it applies to answer 503.
    pub error: Option<String>,
    /// How much request body its plugins read, if any.
    pub body_limit: Option<usize>,
    /// Whether it authenticates: consumers' plugins may then run.
    pub auth: bool,
    /// The WAF profile bound to the flow: it wins over the route's.
    pub waf: Option<Arc<crate::waf::Waf>>,
    /// As [`CompiledRoute::graphql`] and [`CompiledRoute::graphql_body`].
    pub graphql: bool,
    pub graphql_body: bool,
}

impl CompiledFlow {
    /// Whether the flow applies to the request.
    pub fn applies(
        &self,
        req: &crate::plugins::RequestInfo,
        ctx: &crate::plugins::PluginCtx,
    ) -> bool {
        if let Some(r) = &self.router {
            if r.find(req.host, req.path, req.method).is_none() {
                return false;
            }
        }
        match &self.vars {
            Some(e) => crate::vars::matches(e, req, ctx),
            None => true,
        }
    }
}

/// Which flows a path can apply to, by their URIs, built with the flows:
/// a flow none of whose URIs can match the path is not looked at. Which
/// of them apply is still for their routers and vars to say.
#[derive(Debug, Default)]
pub struct FlowIndex {
    /// Flows with no URI to look up by (no condition at all).
    general: Vec<usize>,
    exact: HashMap<Box<str>, Vec<usize>>,
    /// The parts of URIs before their first parameter or `*`, as a tree:
    /// a prefix's children are the longer ones that start with it.
    prefixes: Vec<FlowPrefix>,
    /// The prefixes that start with no other.
    roots: Vec<usize>,
}

/// Siblings are sorted by key. No sibling is a prefix of another, so a
/// path walks down one branch and stops where it parts from it.
#[derive(Debug)]
struct FlowPrefix {
    key: Box<str>,
    flows: Vec<usize>,
    children: Vec<usize>,
}

impl FlowIndex {
    /// `uris`: each flow's, `None` for one without a router; `params`: as
    /// the flows' routers are built.
    fn new<'a>(flows: impl Iterator<Item = Option<&'a [String]>>, params: bool) -> FlowIndex {
        use crate::router::{uri_key, UriKey};
        let mut index = FlowIndex::default();
        let mut prefixes = std::collections::BTreeMap::<&str, Vec<usize>>::new();
        let mut keys = Vec::new();
        for (i, uris) in flows.enumerate() {
            let Some(uris) = uris else {
                index.general.push(i);
                continue;
            };
            // Within one flow, a broader prefix already selects the router
            // for every key below it. Keep all URIs in the router itself.
            keys.clear();
            keys.extend(uris.iter().map(|uri| match uri_key(uri, params) {
                UriKey::Prefix(key) => (key, false),
                UriKey::Exact(key) => (key, true),
            }));
            keys.sort_unstable();
            keys.dedup();
            let mut covered: Option<&str> = None;
            for &(key, exact) in &keys {
                if covered.is_some_and(|prefix| key.starts_with(prefix)) {
                    continue;
                }
                if exact {
                    index.exact.entry(key.into()).or_default().push(i);
                } else {
                    prefixes.entry(key).or_default().push(i);
                    covered = Some(key);
                }
            }
        }

        // Lexicographic order visits a prefix before all its descendants.
        let mut ancestors: Vec<usize> = Vec::new();
        for (key, flows) in prefixes {
            let next = index.prefixes.len();
            while let Some(&i) = ancestors.last() {
                if key.starts_with(index.prefixes[i].key.as_ref()) {
                    break;
                }
                ancestors.pop();
            }
            if let Some(&i) = ancestors.last() {
                index.prefixes[i].children.push(next);
            } else {
                index.roots.push(next);
            }
            index.prefixes.push(FlowPrefix {
                key: key.into(),
                flows,
                children: Vec::new(),
            });
            ancestors.push(next);
        }
        index
    }

    /// The flows that can apply to `path`, in flow order. Each is in one
    /// list at most that the path reaches (a flow's keys covered by another
    /// of its prefixes are left out), so none comes twice.
    fn candidates(&self, path: &str) -> Vec<usize> {
        let mut out = self.general.clone();
        if let Some(e) = self.exact.get(path) {
            out.extend(e);
        }
        let mut level = &self.roots;
        let mut at = 0;
        while !level.is_empty() {
            // Only the last sibling <= path can be its prefix.
            let rest = &path[at..];
            let n = level.partition_point(|&i| &self.prefixes[i].key[at..] <= rest);
            if n == 0 {
                break;
            }
            let p = &self.prefixes[level[n - 1]];
            if !rest.starts_with(&p.key[at..]) {
                break;
            }
            out.extend(&p.flows);
            at = p.key.len();
            level = &p.children;
        }
        out.sort_unstable();
        out
    }
}

impl Compiled {
    /// The platform flows that apply to a request, in the order they run:
    /// of those its path can select ([`FlowIndex`]), those whose hosts,
    /// methods, URIs and vars accept it.
    pub fn flows_for(
        &self,
        req: &crate::plugins::RequestInfo,
        ctx: &crate::plugins::PluginCtx,
    ) -> Vec<&CompiledFlow> {
        if self.flows.is_empty() {
            return Vec::new();
        }
        self.flow_candidates(req.path)
            .into_iter()
            .map(|i| &self.flows[i])
            .filter(|f| f.applies(req, ctx))
            .collect()
    }

    /// Indexes into `flows` of those `path` can select.
    pub(crate) fn flow_candidates(&self, path: &str) -> Vec<usize> {
        self.flow_index.candidates(path)
    }

    /// The WAF profile inspecting a request: the first flow's that binds
    /// one, else the route's.
    pub fn waf<'a>(
        &self,
        route: &'a CompiledRoute,
        flows: &[&'a CompiledFlow],
    ) -> Option<&'a Arc<crate::waf::Waf>> {
        flows
            .iter()
            .find_map(|f| f.waf.as_ref())
            .or(route.waf.as_ref())
    }

    /// How much request body to read for `route` and the `flows` applying.
    pub fn body_limit(&self, route: &CompiledRoute, flows: &[&CompiledFlow]) -> Option<usize> {
        let auth = flows.iter().any(|f| f.auth);
        [
            route.body_limit,
            flows.iter().filter_map(|f| f.body_limit).max(),
            self.consumer_body_limit.filter(|_| auth),
        ]
        .into_iter()
        .flatten()
        .max()
    }

    /// Whether the plugins of a request may read its GraphQL variables:
    /// those of the route, of its flows, and behind their auth, the
    /// consumers' (the global rules' are in the route's).
    pub fn graphql_body(&self, route: &CompiledRoute, flows: &[&CompiledFlow]) -> bool {
        route.graphql_body
            || flows.iter().any(|f| f.graphql_body)
            || (self.consumer_graphql && flows.iter().any(|f| f.auth))
    }

    /// Whether a flow that may apply to the request matches on its GraphQL
    /// variables.
    pub fn flows_match_graphql(&self, req: &crate::plugins::RequestInfo) -> bool {
        !self.flows.is_empty()
            && self.flow_candidates(req.path).into_iter().any(|i| {
                let f = &self.flows[i];
                f.graphql
                    && f.router
                        .as_ref()
                        .is_none_or(|r| r.find(req.host, req.path, req.method).is_some())
            })
    }
}

pub struct Compiled {
    pub revision: u64,
    pub router: Router,
    pub routes: Vec<CompiledRoute>,
    /// Redact the P1 query source on failures before a route is known.
    pub has_plan_routes: bool,
    /// Plugins of all global rules, rule by rule, each rule by priority.
    pub global: Vec<PluginRef>,
    /// Set when a global rule cannot be built: every request answers 503.
    pub global_error: Option<String>,
    /// Enabled platform flows, in the order they run.
    pub flows: Vec<CompiledFlow>,
    pub flow_index: FlowIndex,
    pub consumers: Consumers,
    /// Downstream TLS certificates by SNI.
    pub tls: CertStore,
    /// Problems found while compiling, for logs and the status endpoint.
    pub warnings: Vec<String>,
    /// Plugin metadata by plugin name.
    pub plugin_metadata: Arc<HashMap<String, Value>>,
    /// The most request body consumers' plugins read.
    pub consumer_body_limit: Option<usize>,
    /// A consumer's or consumer group's plugins use the GraphQL variables.
    pub consumer_graphql: bool,
    /// Some route, flow or consumer uses the GraphQL variables.
    pub has_graphql: bool,
    /// Compiled protos by id, for grpc-transcode.
    pub protos: plugins::transform::grpc_transcode::proto::Protos,
    /// Stream (layer 4) routes.
    pub stream: crate::stream::Routes,
    /// Whether a route or flow binds a WAF profile.
    pub has_waf: bool,
    /// The plan kinds of the snapshot and the lease of its pair (see
    /// `plans`).
    pub access: crate::plans::Access,
}

use crate::waf::Profiles;

/// The profile a platform flow's `waf` entry binds, if it is not disabled.
fn waf_entry(
    conf: Option<Value>,
    profiles: &Profiles<'_>,
    errors: &mut Vec<String>,
) -> Option<Arc<crate::waf::Waf>> {
    let conf = conf.filter(|c| !disabled(c))?;
    let Some(id) = conf.get("profile").and_then(Value::as_str) else {
        errors.push("waf: profile is required".into());
        return None;
    };
    waf_profile(id, profiles, errors)
}

fn waf_profile(
    id: &str,
    profiles: &Profiles<'_>,
    errors: &mut Vec<String>,
) -> Option<Arc<crate::waf::Waf>> {
    match profiles.get(id) {
        Some(Ok(waf)) => Some(waf),
        Some(Err(e)) => {
            errors.push(format!("waf profile {id}: {e}"));
            None
        }
        None => {
            errors.push(format!("waf profile {id} not found"));
            None
        }
    }
}

/// The ids of the profiles naming each route, and each service.
struct WafBindings<'a> {
    routes: HashMap<&'a str, Vec<&'a str>>,
    services: HashMap<&'a str, Vec<&'a str>>,
}

impl<'a> WafBindings<'a> {
    fn new(s: &'a Snapshot) -> Self {
        let mut b = WafBindings {
            routes: HashMap::new(),
            services: HashMap::new(),
        };
        for p in &s.waf_profiles {
            for r in &p.routes {
                b.routes.entry(r).or_default().push(&p.id);
            }
            for svc in &p.services {
                b.services.entry(svc).or_default().push(&p.id);
            }
        }
        b
    }

    /// The profile of a route: the one naming it, else its service's.
    fn of(
        &self,
        route: &str,
        service: Option<&str>,
        profiles: &Profiles<'_>,
        errors: &mut Vec<String>,
    ) -> Option<Arc<crate::waf::Waf>> {
        let ids = self
            .routes
            .get(route)
            .or_else(|| service.and_then(|s| self.services.get(s)))?;
        if let [id] = ids[..] {
            return waf_profile(id, profiles, errors);
        }
        let mut ids = ids.clone();
        ids.sort_unstable();
        errors.push(format!("bound to WAF profiles {}", ids.join(" and ")));
        None
    }
}

fn disabled(conf: &Value) -> bool {
    conf.get("_meta")
        .and_then(|m| m.get("disable"))
        .and_then(Value::as_bool)
        == Some(true)
}

/// Builds the plugins of `set`, sorted by descending priority. `owner` names
/// the object each plugin comes from (`route:1`, `service:s`...), which keys
/// its state. Problems are appended to `errors`.
pub(crate) fn build_chain(
    set: &Map<String, Value>,
    owner: impl Fn(&str) -> String,
    skip: impl Fn(&str) -> bool,
    upstreams: &plugins::Upstreams,
    errors: &mut Vec<String>,
) -> Vec<PluginRef> {
    build_chain_with(
        set,
        owner,
        skip,
        |name, conf, owner| plugins::build(name, conf, owner, upstreams),
        errors,
    )
}

/// [`build_chain`] with another plugin builder (the stream routes').
pub(crate) fn build_chain_with(
    set: &Map<String, Value>,
    owner: impl Fn(&str) -> String,
    skip: impl Fn(&str) -> bool,
    build: impl Fn(&str, &Value, &str) -> Result<Option<Box<dyn plugins::Plugin>>, BuildError>,
    errors: &mut Vec<String>,
) -> Vec<PluginRef> {
    let mut chain: Vec<PluginRef> = Vec::new();
    for (name, conf) in set {
        if skip(name) || disabled(conf) {
            continue;
        }
        // never as if the list were empty: an allow list would let no one
        // in, a deny list everyone
        if let Some(list) = crate::lists::unresolved(conf) {
            errors.push(format!("plugin {name}: no usable list {list}"));
            continue;
        }
        match build(name, conf, &owner(name)) {
            Ok(Some(p)) => match plugins::meta_filter::wrap(p.into(), conf) {
                Ok(p) => chain.push(p),
                Err(why) => errors.push(format!("plugin {name}: {why}")),
            },
            Ok(None) => {}
            Err(BuildError::Unsupported(what)) => {
                errors.push(format!("plugin {what} is not supported yet"))
            }
            Err(BuildError::Invalid(why)) => errors.push(why),
        }
    }
    chain.sort_by_key(|p| std::cmp::Reverse(p.priority()));
    chain
}

fn by_id(sets: &[PluginSet]) -> HashMap<&str, &PluginSet> {
    sets.iter().map(|s| (s.id.as_str(), s)).collect()
}

pub fn compile(s: &Snapshot, revision: u64) -> Compiled {
    plugins::state::prune();
    let mut warnings = Vec::new();
    let upstreams: plugins::Upstreams = s
        .upstreams
        .iter()
        .filter_map(|u| u.id.as_deref().map(|id| (id, u)))
        .collect();
    let services: HashMap<&str, _> = s
        .services
        .iter()
        .map(|svc| (svc.id.as_str(), svc))
        .collect();
    let plugin_configs = by_id(&s.plugin_configs);
    let lists = crate::lists::Catalog::new(s, &mut warnings);
    let profiles = crate::waf::compile_profiles(&s.waf_profiles);
    let bindings = WafBindings::new(s);

    let mut specs = Vec::new();
    let mut routes = Vec::new();
    for r in s.routes.iter().filter(|r| r.enabled()) {
        let mut errors = Vec::new();
        let service = match r.service_id.as_deref() {
            Some(id) => {
                let svc = services.get(id).copied();
                if svc.is_none() {
                    errors.push(format!("service {id} not found"));
                }
                svc
            }
            None => None,
        };

        // Plugins: service < plugin config < route.
        let mut merged: Map<String, Value> = service.map(|s| s.plugins.clone()).unwrap_or_default();
        if let Some(id) = r.plugin_config_id.as_deref() {
            match plugin_configs.get(id) {
                Some(pc) => {
                    for (k, v) in &pc.plugins {
                        if !r.plugins.contains_key(k) {
                            merged.insert(k.clone(), v.clone());
                        }
                    }
                }
                None => errors.push(format!("plugin config {id} not found")),
            }
        }
        for (k, v) in &r.plugins {
            merged.insert(k.clone(), v.clone());
        }
        let pc = r
            .plugin_config_id
            .as_deref()
            .and_then(|id| plugin_configs.get(id));
        let owner = |name: &str| {
            if r.plugins.contains_key(name) {
                format!("route:{}", r.id)
            } else if let Some(pc) = pc.filter(|pc| pc.plugins.contains_key(name)) {
                format!("plugin_config:{}", pc.id)
            } else {
                format!("service:{}", r.service_id.as_deref().unwrap_or_default())
            }
        };
        if merged.remove("waf").is_some() {
            errors.push(
                "the waf entry belongs to platform flows: name routes and services in \
                 their WAF profile"
                    .into(),
            );
        }
        let waf = bindings.of(&r.id, r.service_id.as_deref(), &profiles, &mut errors);
        let graphql = r.vars.as_ref().is_some_and(crate::graphql::mentions);
        let graphql_body = graphql || merged.values().any(crate::graphql::mentions);
        lists.apply(&mut merged);
        let chain = build_chain(&merged, owner, |_| false, &upstreams, &mut errors);

        // Upstream: route inline, route reference, service inline, service reference.
        let upstream = r
            .upstream
            .as_ref()
            .or_else(|| {
                r.upstream_id
                    .as_deref()
                    .and_then(|id| upstreams.get(id).copied())
            })
            .or_else(|| service.and_then(|s| s.upstream.as_ref()))
            .or_else(|| {
                service
                    .and_then(|s| s.upstream_id.as_deref())
                    .and_then(|id| upstreams.get(id).copied())
            });
        // health state is kept per upstream object: inline ones by their owner
        let owner = if r.upstream.is_some() {
            Some(format!("routes/{}", r.id))
        } else if r.upstream_id.is_none() {
            service
                .filter(|s| s.upstream.is_some())
                .map(|s| format!("services/{}", s.id))
        } else {
            None
        };
        let balancer = match upstream {
            Some(up) => {
                match owner.map_or_else(|| Balancer::new(up), |o| Balancer::owned(up, &o)) {
                    Ok(b) => Some(Arc::new(b)),
                    Err(e) => {
                        errors.push(e);
                        None
                    }
                }
            }
            // ai-proxy calls the provider itself: no upstream needed
            None if AI_ORIGINS.iter().any(|p| merged.contains_key(*p)) => None,
            None => {
                errors.push("no upstream".into());
                None
            }
        };

        let mut matcher = RouteMatch::default();
        if r.filter_func.is_some() {
            errors.push("filter_func (Lua) is not supported".into());
        }
        if let Some(v) = &r.vars {
            match crate::expr::Expr::compile(v) {
                Ok(e) => matcher.vars = Some(e),
                Err(e) => errors.push(format!("vars: {e}")),
            }
        }
        let addrs: Vec<&String> = r.remote_addr.iter().chain(&r.remote_addrs).collect();
        if !addrs.is_empty() {
            match crate::ipmatch::IpMatcher::new(&addrs) {
                Ok(m) => matcher.remote_addrs = Some(m),
                Err(e) => errors.push(format!("remote_addrs: {e}")),
            }
        }

        let (plan, invalid_binding) = match crate::plans::call::Binding::of(r.raw.as_deref()) {
            Ok(b) => (b, false),
            Err(e) => {
                errors.push(e);
                (None, true)
            }
        };
        if plan.is_some() && chain.iter().any(|p| p.is_auth()) {
            errors.push("plan_binding: authentication belongs to the plan's security".into());
        }
        let error = (!errors.is_empty()).then(|| errors.join("; "));
        if let Some(e) = &error {
            warnings.push(format!("route {}: {e}", r.id));
        }
        let hosts = if r.all_hosts().is_empty() {
            service.map(|s| s.hosts.clone()).unwrap_or_default()
        } else {
            r.all_hosts()
        };
        specs.push(RouteSpec {
            index: routes.len(),
            uris: r.all_uris(),
            hosts,
            methods: r.methods.clone(),
            priority: r.priority,
        });
        routes.push(CompiledRoute {
            id: r.id.clone(),
            meta: Arc::new(RouteMeta {
                name: r.name.clone(),
                service_name: service.and_then(|s| s.name.clone()),
                uris: r.all_uris(),
                route: without_upstream(r.raw.as_ref()),
                service: without_upstream(service.and_then(|s| s.raw.as_ref())),
            }),
            matcher,
            service_id: r.service_id.clone(),
            plugins: chain,
            balancer,
            body_limit: None,
            waf,
            graphql,
            graphql_body,
            websocket: r
                .enable_websocket
                .or(service.and_then(|s| s.enable_websocket))
                .unwrap_or(false),
            error,
            plan,
            invalid_binding,
        });
    }

    // Global rules, in order.
    let mut global = Vec::new();
    let mut global_errors = Vec::new();
    for rule in &s.global_rules {
        let mut errors = Vec::new();
        let owner = |_: &str| format!("global_rule:{}", rule.id);
        global.extend(build_chain(
            &lists.with_expanded(&rule.plugins),
            owner,
            |_| false,
            &upstreams,
            &mut errors,
        ));
        global_errors.extend(
            errors
                .into_iter()
                .map(|e| format!("global rule {}: {e}", rule.id)),
        );
    }
    warnings.extend(global_errors.iter().cloned());
    let global_error = (!global_errors.is_empty()).then(|| global_errors.join("; "));

    let (flows, flow_index) = compile_flows(s, &upstreams, &profiles, &lists, &mut warnings);
    for (id, e) in profiles.errors() {
        warnings.push(format!("waf profile {id}: {e}"));
    }
    let consumers = compile_consumers(s, &upstreams, &lists, &mut warnings);

    // Which routes read the request body: their own plugins, global rules,
    // and, behind an auth plugin, any consumer's. Platform flows add theirs
    // per request, where they apply (Compiled::body_limit).
    let global_limit = body_limit(&global);
    let consumer_limit = consumers
        .by_name
        .values()
        .filter_map(|c| body_limit(&c.plugins))
        .max();
    let global_graphql = s
        .global_rules
        .iter()
        .any(|g| g.plugins.values().any(crate::graphql::mentions));
    let consumer_graphql = s
        .consumers
        .iter()
        .map(|c| &c.plugins)
        .chain(s.consumer_groups.iter().map(|g| &g.plugins))
        .any(|p| p.values().any(crate::graphql::mentions));
    for r in &mut routes {
        let auth = r.plugins.iter().any(|p| p.is_auth());
        r.graphql_body |= global_graphql || (consumer_graphql && auth);
        r.body_limit = [
            body_limit(&r.plugins),
            global_limit,
            consumer_limit.filter(|_| auth),
        ]
        .into_iter()
        .flatten()
        .max();
    }
    let tls = CertStore::compile(&s.ssls, &mut warnings);
    let protos = plugins::transform::grpc_transcode::proto::compile_all(&s.protos, &mut warnings);
    let stream = crate::stream::compile_with_lists(
        s,
        &upstreams,
        &services,
        crate::stream::modes(),
        &lists,
        &mut warnings,
    );
    let access = crate::plans::Access::compile(s, &mut warnings);

    Compiled {
        access,
        has_waf: routes.iter().any(|r| r.waf.is_some()) || flows.iter().any(|f| f.waf.is_some()),
        protos,
        stream,
        consumer_body_limit: consumer_limit,
        consumer_graphql,
        has_graphql: consumer_graphql
            || routes.iter().any(|r| r.graphql_body)
            || flows.iter().any(|f| f.graphql_body),
        revision,
        router: Router::new(&specs),
        has_plan_routes: routes.iter().any(|r| r.plan.is_some() || r.invalid_binding),
        routes,
        global,
        global_error,
        flows,
        flow_index,
        consumers,
        tls,
        warnings,
        plugin_metadata: Arc::new(
            s.plugin_metadata
                .iter()
                .map(|m| (m.id.clone(), Value::Object(m.conf.clone())))
                .collect(),
        ),
    }
}

/// Each consumer gets its group's plugins overridden by its own (auth
/// credentials excluded), and its credentials go to the auth indexes.
/// The enabled platform flows, by descending priority then id.
/// The most request body any of `plugins` reads.
fn body_limit(plugins: &[PluginRef]) -> Option<usize> {
    plugins.iter().filter_map(|p| p.request_body_limit()).max()
}

/// The URIs a flow's router is built with: `any` (`/*`) for one with hosts
/// or methods only, none for one with no condition (it has no router).
fn router_uris<'a>(f: &'a crate::config::PlatformFlow, any: &'a [String]) -> Option<&'a [String]> {
    let conditional = !(f.uris.is_empty() && f.hosts.is_empty() && f.methods.is_empty());
    conditional.then_some(if f.uris.is_empty() { any } else { &f.uris[..] })
}

fn compile_flows(
    s: &Snapshot,
    upstreams: &plugins::Upstreams,
    profiles: &Profiles<'_>,
    lists: &crate::lists::Catalog,
    warnings: &mut Vec<String>,
) -> (Vec<CompiledFlow>, FlowIndex) {
    let mut enabled: Vec<_> = s.platform_flows.iter().filter(|f| f.enabled()).collect();
    enabled.sort_by(|a, b| b.priority.cmp(&a.priority).then_with(|| a.id.cmp(&b.id)));
    let any = ["/*".to_string()];
    let index = FlowIndex::new(
        enabled.iter().map(|f| router_uris(f, &any)),
        crate::router::uri_params(),
    );
    let flows = enabled
        .into_iter()
        .map(|f| {
            let mut errors = Vec::new();
            let post = match f.stage.as_deref() {
                None | Some("pre") => false,
                Some("post") => true,
                Some(other) => {
                    errors.push(format!("unknown stage {other:?}"));
                    false
                }
            };
            let owner = |_: &str| format!("platform_flow:{}", f.id);
            let mut set = f.plugins.clone();
            lists.apply(&mut set);
            let waf = waf_entry(set.remove("waf"), profiles, &mut errors);
            let plugins = build_chain(&set, owner, |_| false, upstreams, &mut errors);
            let router = router_uris(f, &any).map(|uris| {
                Router::new(&[RouteSpec {
                    index: 0,
                    uris: uris.to_vec(),
                    hosts: f.hosts.clone(),
                    methods: f.methods.clone(),
                    priority: 0,
                }])
            });
            let vars = f
                .vars
                .as_ref()
                .and_then(|v| match crate::expr::Expr::compile(v) {
                    Ok(e) => Some(e),
                    Err(e) => {
                        errors.push(format!("vars: {e}"));
                        None
                    }
                });
            let error = (!errors.is_empty()).then(|| errors.join("; "));
            if let Some(e) = &error {
                warnings.push(format!("platform flow {}: {e}", f.id));
            }
            let graphql = f.vars.as_ref().is_some_and(crate::graphql::mentions);
            CompiledFlow {
                graphql,
                graphql_body: graphql || f.plugins.values().any(crate::graphql::mentions),
                id: f.id.clone(),
                post,
                router,
                vars,
                body_limit: body_limit(&plugins),
                auth: plugins.iter().any(|p| p.is_auth()),
                plugins,
                waf,
                error,
            }
        })
        .collect();
    (flows, index)
}

fn compile_consumers(
    s: &Snapshot,
    upstreams: &plugins::Upstreams,
    lists: &crate::lists::Catalog,
    warnings: &mut Vec<String>,
) -> Consumers {
    let groups = by_id(&s.consumer_groups);
    let is_auth = |name: &str| AUTH_PLUGINS.contains(&name);
    let mut index = Consumers::default();
    for c in &s.consumers {
        let mut errors = Vec::new();
        let mut merged = Map::new();
        if let Some(gid) = c.group_id.as_deref() {
            match groups.get(gid) {
                Some(g) => merged.extend(g.plugins.clone()),
                None => errors.push(format!("consumer group {gid} not found")),
            }
        }
        for (k, v) in &c.plugins {
            merged.insert(k.clone(), v.clone());
        }
        let owner = |name: &str| match c.group_id.as_deref() {
            Some(g) if !c.plugins.contains_key(name) => format!("consumer_group:{g}"),
            _ => format!("consumer:{}", c.username),
        };
        lists.apply(&mut merged);
        let plugins = build_chain(&merged, owner, is_auth, upstreams, &mut errors);
        let error = (!errors.is_empty()).then(|| errors.join("; "));
        if let Some(e) = &error {
            warnings.push(format!("consumer {}: {e}", c.username));
        }
        let consumer = Arc::new(Consumer {
            username: c.username.clone(),
            group_id: c.group_id.clone(),
            custom_id: c.custom_id().map(str::to_string),
            plugins,
            error,
            raw: c.raw.clone(),
            service: c.labels.get(plugins::SERVICE_LABEL).cloned(),
        });
        index.by_name.insert(c.username.clone(), consumer.clone());
        for name in c.plugins.keys().filter(|n| is_auth(n)) {
            let conf = &merged[name];
            if let Err(e) = plugins::index_credential(name, conf, &consumer, &mut index) {
                warnings.push(format!("consumer {}: {e}", c.username));
            }
        }
    }
    index
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn snapshot(v: Value) -> Snapshot {
        Snapshot::from_json(&v.to_string()).unwrap()
    }

    fn route<'a>(c: &'a Compiled, path: &str) -> &'a CompiledRoute {
        &c.routes[c.router.find("h", path, "GET").expect("route")]
    }

    /// Runs one GET for `path` through the route's plugins; returns the status
    /// a plugin answered, or 0 when the request would be proxied.
    fn hit(c: &Compiled, path: &str) -> u16 {
        hit_as(c, path, None)
    }

    /// [`hit`], with `apikey: key` when given.
    fn hit_as(c: &Compiled, path: &str, key: Option<&str>) -> u16 {
        use crate::plugins::{testutil::Req, PluginCtx};
        let r = route(c, path);
        let mut req = Req::get(path);
        if let Some(key) = key {
            req.headers.insert("apikey", key.parse().unwrap());
        }
        req.route_id = r.id.clone();
        req.service_id = r.service_id.clone();
        let mut ctx = PluginCtx::default();
        let flows = c.flows_for(&req.info(), &ctx);
        match crate::plugins::testutil::block_on(crate::pipeline::run(
            c,
            r,
            &flows,
            &req.info(),
            &mut ctx,
        )) {
            Ok(()) => 0,
            Err(reply) => reply.status,
        }
    }

    #[test]
    fn enable_websocket_is_the_routes_else_its_services() {
        let c = compile(
            &snapshot(json!({
                "routes": [
                    {"id": "a", "uri": "/a", "upstream_id": "u", "enable_websocket": true},
                    {"id": "b", "uri": "/b", "upstream_id": "u"},
                    {"id": "c", "uri": "/c", "service_id": "s"},
                    {"id": "d", "uri": "/d", "service_id": "s", "enable_websocket": false}
                ],
                "services": [{"id": "s", "upstream_id": "u", "enable_websocket": true}],
                "upstreams": [{"id": "u", "nodes": {"up:80": 1}}]
            })),
            1,
        );
        let ws: Vec<bool> = ["/a", "/b", "/c", "/d"]
            .iter()
            .map(|p| route(&c, p).websocket)
            .collect();
        assert_eq!(ws, [true, false, true, false]);
    }

    fn limited(extra_route: Option<Value>, count: u64) -> Snapshot {
        let mut routes = vec![json!({"id": "lim", "uri": "/lim", "upstream_id": "u",
            "plugins": {"limit-count": {"count": count, "time_window": 60, "rejected_code": 429}}})];
        routes.extend(extra_route);
        snapshot(json!({"routes": routes, "upstreams": [{"id": "u", "nodes": {"up:80": 1}}]}))
    }

    /// The id of the route serving `req`.
    fn served(c: &Compiled, req: &crate::plugins::testutil::Req) -> Option<String> {
        let ctx = crate::plugins::PluginCtx::default();
        let info = req.info();
        c.router
            .find_where("h", &req.path, &req.method, |i| {
                c.routes[i].accepts(&info, &ctx)
            })
            .map(|i| c.routes[i].id.clone())
    }

    #[test]
    fn nested_flow_prefixes_keep_siblings_and_emit_each_candidate_once() {
        let patterns = [
            vec!["/a*", "/a", "/aa*", "/abc", "/a*"],
            vec!["/abc*", "/ab*"],
            vec!["/abé*", "/ac*"],
            vec!["/á*", "/aa/*"],
            vec!["/abé/x"],
            vec!["/abé/x*", "/abé/xy*"],
            vec!["/b*", "/abc*"],
            vec!["/a/:id", "/a/é/x", "/b/:id"],
            vec!["/a", "/ab*", "/ab"],
        ];
        let patterns = patterns.map(|row| row.into_iter().map(str::to_owned).collect::<Vec<_>>());
        for params in [false, true] {
            let index = FlowIndex::new(patterns.iter().map(|v| Some(&v[..])), params);
            for path in [
                "",
                "/",
                "/a",
                "/aa",
                "/aa/",
                "/a/é/x",
                "/ab",
                "/abc",
                "/abcd",
                "/abé",
                "/abé/x",
                "/abé/xy",
                "/abé/xyz",
                "/ac",
                "/ad",
                "/á",
                "/áb",
                "/b",
                "/b/x",
                "/c",
            ] {
                let expected: Vec<_> = patterns
                    .iter()
                    .enumerate()
                    .filter(|(_, uris)| {
                        uris.iter()
                            .any(|uri| match crate::router::uri_key(uri, params) {
                                crate::router::UriKey::Exact(key) => path == key,
                                crate::router::UriKey::Prefix(key) => path.starts_with(key),
                            })
                    })
                    .map(|(i, _)| i)
                    .collect();
                assert_eq!(index.candidates(path), expected, "{path} params={params}");
            }
        }
    }

    #[test]
    fn five_hundred_distinct_prefix_lengths_keep_every_matching_flow() {
        let keys: Vec<_> = (0..500)
            .map(|i| [format!("/catalog/{}*", "a".repeat(i))])
            .collect();
        let index = FlowIndex::new(keys.iter().map(|v| Some(&v[..])), false);
        assert!(index
            .candidates(&format!("/orders/{}", "x".repeat(504)))
            .is_empty());
        for n in [0, 1, 50, 250, 499, 600] {
            let path = format!("/catalog/{}x", "a".repeat(n));
            let expected: Vec<_> = (0..=n.min(499)).collect();
            assert_eq!(index.candidates(&path), expected);
        }
    }

    /// Flows of every kind of condition, many sharing a URI, in an order
    /// set by priorities with ties (broken by id).
    fn many_flows() -> Snapshot {
        let mut flows = vec![];
        let uris = [
            "/a",
            "/a/b",
            "/a/*",
            "/a*",
            "/ab",
            "/users/:id",
            "/users/:id/x",
            "/files/*/raw",
            "/",
            "/*",
            "/ç/é",
            "/ç*",
            "/q%20x",
        ];
        for (i, u) in uris.iter().enumerate() {
            flows.push(
                json!({"id": format!("u{i:02}"), "uris": [u], "priority": i % 3, "plugins": {}}),
            );
            flows.push(
                json!({"id": format!("m{i:02}"), "uris": [u, "/other"], "methods": ["POST"],
                              "priority": i % 2, "plugins": {}}),
            );
            flows.push(
                json!({"id": format!("h{i:02}"), "uris": [u], "hosts": ["*.example.com"],
                              "priority": 1, "plugins": {}}),
            );
            flows.push(json!({"id": format!("v{i:02}"), "uris": [u],
                              "vars": [["http_x_flow", "==", "1"]], "priority": 0, "plugins": {}}));
        }
        for i in 0..40 {
            flows.push(
                json!({"id": format!("x{i:02}"), "uris": [format!("/never/{i}")], "priority": 2,
                              "plugins": {}}),
            );
        }
        flows.push(json!({"id": "all", "priority": 1, "plugins": {}}));
        flows.push(json!({"id": "all-post", "stage": "post", "priority": 1, "plugins": {}}));
        flows.push(json!({"id": "host-only", "hosts": ["api.example.com"], "plugins": {}}));
        flows.push(json!({"id": "method-only", "methods": ["GET"], "priority": 5, "plugins": {}}));
        flows.push(json!({"id": "vars-only", "vars": [["http_x_flow", "==", "1"]], "plugins": {}}));
        flows.push(json!({"id": "off", "status": 0, "uris": ["/a"], "plugins": {}}));
        snapshot(json!({"platform_flows": flows}))
    }

    #[test]
    fn flows_chosen_are_those_of_a_scan_of_all_of_them() {
        use crate::plugins::{testutil::Req, PluginCtx};
        let c = compile(&many_flows(), 1);
        let ctx = PluginCtx::default();
        let paths = [
            "/",
            "",
            "*",
            "/a",
            "/a/",
            "/a/b",
            "/a/b/c",
            "/ab",
            "/abc",
            "/b",
            "/users/1",
            "/users/1/x",
            "/users/",
            "/users",
            "/files/1/raw",
            "/files/1/raw/2",
            "/ç/é",
            "/ç",
            "/çx",
            "/q%20x",
            "/q",
            "/never/1",
            "/never/1/2",
            "/other",
            "//a",
            // `:id` is literal unless URI parameters are on
            "/users/:id",
            "/users/:id/x",
        ];
        let mut seen = std::collections::HashSet::new();
        for path in paths {
            for (method, host, flag) in [
                ("GET", "h", false),
                ("POST", "h", false),
                ("GET", "api.example.com", false),
                ("PUT", "x.example.com", true),
            ] {
                let mut req = Req::get(path);
                req.method = method.into();
                req.host = host.into();
                if flag {
                    req.headers.insert("x-flow", "1".parse().unwrap());
                }
                let info = req.info();
                let ids =
                    |f: Vec<&CompiledFlow>| f.iter().map(|f| f.id.clone()).collect::<Vec<_>>();
                let scan = ids(c.flows.iter().filter(|f| f.applies(&info, &ctx)).collect());
                assert_eq!(
                    ids(c.flows_for(&info, &ctx)),
                    scan,
                    "{method} {host} {path} {flag}"
                );
                seen.extend(scan);
            }
        }
        // every flow applied somewhere but those that never can
        let never: Vec<_> = c
            .flows
            .iter()
            .map(|f| &f.id)
            .filter(|id| !seen.contains(*id))
            .collect();
        assert!(never.iter().all(|id| id.starts_with('x')), "{never:?}");
    }

    /// With URI parameters on or off: every flow whose router takes a path
    /// is among the index's candidates for it.
    #[test]
    fn the_index_offers_every_flow_its_router_takes() {
        let uris = [
            "/a",
            "/a/*",
            "/a*",
            "/users/:id",
            "/users/:id/x",
            "/files/*/raw",
            "/:any",
            "/*",
            "/ç/:é",
            "/x:y",
            "/",
        ];
        let paths = [
            "/",
            "/a",
            "/a/1",
            "/ab",
            "/users/1",
            "/users/:id",
            "/users/1/x",
            "/files/1/raw",
            "/ç/é",
            "/x:y",
            "/xz",
            "/anything",
            "",
            "*",
        ];
        for params in [false, true] {
            let flows: Vec<Vec<String>> = uris.iter().map(|u| vec![u.to_string()]).collect();
            let index = FlowIndex::new(flows.iter().map(|u| Some(&u[..])), params);
            for path in paths {
                let candidates = index.candidates(path);
                for (i, u) in flows.iter().enumerate() {
                    let spec = RouteSpec {
                        uris: u.clone(),
                        ..Default::default()
                    };
                    let takes = Router::with_params(&[spec], params)
                        .find("h", path, "GET")
                        .is_some();
                    assert!(!takes || candidates.contains(&i), "{params} {path} {u:?}");
                }
            }
        }
    }

    #[test]
    fn flows_whose_uris_cannot_match_the_path_are_not_looked_at() {
        let mut flows: Vec<Value> = (0..500)
            .map(|i| json!({"id": format!("e{i:03}"), "uris": [format!("/flow/{i}")], "plugins": {}}))
            .collect();
        flows.extend((0..100).map(
            |i| json!({"id": format!("p{i:03}"), "uris": [format!("/flow{i}/*")], "plugins": {}}),
        ));
        flows.push(json!({"id": "all", "plugins": {}}));
        flows.push(json!({"id": "any-path", "hosts": ["h"], "plugins": {}}));
        let c = compile(&snapshot(json!({"platform_flows": flows})), 1);
        let ids = |path| -> Vec<String> {
            c.flow_candidates(path)
                .into_iter()
                .map(|i| c.flows[i].id.clone())
                .collect()
        };
        assert_eq!(ids("/orders/42"), ["all", "any-path"]);
        assert_eq!(ids("/flow/7"), ["all", "any-path", "e007"]);
        assert_eq!(ids("/flow12/x"), ["all", "any-path", "p012"]);
    }

    #[test]
    fn plugin_metadata_and_route_labels_reach_the_plugins() {
        use crate::plugins::{testutil::Req, PluginCtx};
        let c = compile(
            &snapshot(json!({
                "routes": [{"id": "r", "name": "orders", "uris": ["/o", "/o/*"],
                            "service_id": "s", "upstream_id": "u"}],
                "services": [{"id": "s", "name": "shop"}],
                "upstreams": [{"id": "u", "nodes": {"up:80": 1}}],
                "plugin_metadata": [{"id": "opentelemetry", "collector": {"address": "c:4318"}}]
            })),
            1,
        );
        let r = route(&c, "/o/1");
        let mut ctx = PluginCtx::default();
        let req = Req::get("/o/1");
        let flows = c.flows_for(&req.info(), &ctx);
        crate::plugins::testutil::block_on(crate::pipeline::run(
            &c,
            r,
            &flows,
            &req.info(),
            &mut ctx,
        ))
        .unwrap();
        assert_eq!(
            ctx.plugin_metadata.get("opentelemetry"),
            Some(&json!({"collector": {"address": "c:4318"}}))
        );
        let meta = ctx.route_meta.as_deref().unwrap();
        assert_eq!(meta.name.as_deref(), Some("orders"));
        assert_eq!(meta.service_name.as_deref(), Some("shop"));
    }

    #[test]
    fn route_vars_and_remote_addrs_select_routes() {
        use crate::plugins::testutil::Req;
        let c = compile(
            &snapshot(json!({
                "routes": [
                    {"id": "beta", "uri": "/a", "priority": 10, "upstream_id": "u",
                     "vars": [["http_x_beta", "==", "1"]]},
                    {"id": "office", "uri": "/a", "priority": 5, "upstream_id": "u",
                     "remote_addrs": ["10.0.0.0/8", "192.168.1.1"]},
                    {"id": "single", "uri": "/a", "priority": 4, "upstream_id": "u",
                     "remote_addr": "172.16.0.0/12"},
                    {"id": "all", "uri": "/a", "upstream_id": "u"}
                ],
                "upstreams": [{"id": "u", "nodes": {"up:80": 1}}]
            })),
            1,
        );
        assert!(c.warnings.is_empty(), "{:?}", c.warnings);
        let from = |ip: &str| Req::get("/a").with_ip(ip);
        assert_eq!(
            served(&c, &from("8.8.8.8").header("x-beta", "1")).as_deref(),
            Some("beta")
        );
        assert_eq!(served(&c, &from("10.1.2.3")).as_deref(), Some("office"));
        assert_eq!(served(&c, &from("192.168.1.1")).as_deref(), Some("office"));
        assert_eq!(served(&c, &from("172.16.5.5")).as_deref(), Some("single"));
        assert_eq!(served(&c, &from("8.8.8.8")).as_deref(), Some("all"));
    }

    #[test]
    fn unsupported_route_conditions_fail_closed() {
        let c = compile(
            &snapshot(json!({
                "routes": [
                    {"id": "f", "uri": "/f", "upstream_id": "u", "filter_func": "function(vars) return false end"},
                    {"id": "v", "uri": "/v", "upstream_id": "u", "vars": [["arg_a", "=~", "x"]]},
                    {"id": "r", "uri": "/r", "upstream_id": "u", "remote_addrs": ["nope"]}
                ],
                "upstreams": [{"id": "u", "nodes": {"up:80": 1}}]
            })),
            1,
        );
        for path in ["/f", "/v", "/r"] {
            let r = route(&c, path);
            assert!(r.error.is_some(), "{path}");
            // still served by this route (503), never by a broader one
            assert!(r.accepts(
                &crate::plugins::testutil::Req::get(path).info(),
                &Default::default()
            ));
        }
    }

    #[test]
    fn rate_limit_counters_survive_unrelated_changes() {
        let rev1 = compile(&limited(None, 1), 1);
        assert_eq!(hit(&rev1, "/lim"), 0);
        // another route is added: same counter, still exhausted
        let other = json!({"id": "other", "uri": "/other", "upstream_id": "u"});
        let rev2 = compile(&limited(Some(other), 1), 2);
        assert_eq!(hit(&rev2, "/lim"), 429);
        drop(rev1);
        // the plugin's own configuration changes: a fresh counter
        let rev3 = compile(&limited(None, 2), 3);
        assert_eq!(hit(&rev3, "/lim"), 0);
    }

    #[test]
    fn service_rate_limit_is_shared_by_its_routes() {
        let c = compile(
            &snapshot(json!({
                "routes": [
                    {"id": "1", "uri": "/a", "service_id": "s"},
                    {"id": "2", "uri": "/b", "service_id": "s"}
                ],
                "services": [{"id": "s", "upstream_id": "u",
                    "plugins": {"limit-count": {"count": 1, "time_window": 60, "rejected_code": 429}}}],
                "upstreams": [{"id": "u", "nodes": {"up:80": 1}}]
            })),
            1,
        );
        assert_eq!(hit(&c, "/a"), 0);
        assert_eq!(hit(&c, "/b"), 429);
    }

    #[test]
    fn resolves_upstreams_and_service_plugins() {
        let c = compile(
            &snapshot(json!({
                "routes": [
                    {"id": "1", "uri": "/a", "service_id": "s"},
                    {"id": "2", "uri": "/b", "upstream_id": "u2"},
                    {"id": "3", "uri": "/c", "service_id": "s", "plugins": {"key-auth": {"header": "x-key"}}}
                ],
                "services": [{"id": "s", "upstream_id": "u1", "plugins": {"key-auth": {}, "limit-count": {"count": 1, "time_window": 1}}}],
                "upstreams": [{"id": "u1", "nodes": {"one:80": 1}}, {"id": "u2", "nodes": {"two:80": 1}}]
            })),
            7,
        );
        assert_eq!(c.revision, 7);
        let a = route(&c, "/a");
        assert!(a.error.is_none());
        assert_eq!(a.balancer.as_ref().unwrap().pick(&[]).unwrap().host, "one");
        let names: Vec<_> = a.plugins.iter().map(|p| p.name()).collect();
        assert_eq!(names, vec!["key-auth", "limit-count"], "sorted by priority");
        assert_eq!(
            route(&c, "/b")
                .balancer
                .as_ref()
                .unwrap()
                .pick(&[])
                .unwrap()
                .host,
            "two"
        );
        assert_eq!(route(&c, "/c").plugins.len(), 2);
    }

    #[test]
    fn unsupported_plugin_keeps_the_route_but_marks_it_failed() {
        let c = compile(
            &snapshot(json!({"routes": [
                {"id": "secure", "uri": "/admin/*", "priority": 10, "plugins": {"authz-keycloak": {}},
                 "upstream": {"nodes": {"a:1": 1}}},
                {"id": "open", "uri": "/*", "upstream": {"nodes": {"a:1": 1}}}
            ]})),
            1,
        );
        let r = route(&c, "/admin/users");
        assert_eq!(r.id, "secure", "must not fall through to the open route");
        assert!(r.error.as_ref().unwrap().contains("authz-keycloak"));
    }

    #[test]
    fn observability_plugins_and_disabled_plugins_are_ignored() {
        let c = compile(
            &snapshot(
                json!({"routes": [{"id": "1", "uri": "/x", "upstream": {"nodes": {"a:1": 1}},
                "plugins": {"prometheus": {}, "authz-casbin": {"_meta": {"disable": true}}}}]}),
            ),
            1,
        );
        let r = route(&c, "/x");
        assert!(r.error.is_none(), "{:?}", r.error);
        assert!(r.plugins.is_empty());
    }

    #[test]
    fn disabled_routes_and_missing_upstreams() {
        let c = compile(
            &snapshot(json!({"routes": [
                {"id": "off", "uri": "/off", "status": 0, "upstream": {"nodes": {"a:1": 1}}},
                {"id": "nowhere", "uri": "/nowhere"}
            ]})),
            1,
        );
        assert!(c.router.find("h", "/off", "GET").is_none());
        assert_eq!(route(&c, "/nowhere").error.as_deref(), Some("no upstream"));
    }

    #[test]
    fn indexes_consumers_by_key_and_warns_on_duplicates() {
        let c = compile(
            &snapshot(json!({"consumers": [
                {"username": "alice", "plugins": {"key-auth": {"key": "k1"}}},
                {"username": "bob", "plugins": {"key-auth": {"key": "k1"}}},
                {"username": "carol", "plugins": {"key-auth": {"key": "k3"}}}
            ]})),
            1,
        );
        assert_eq!(
            c.consumers
                .by_api_key
                .get("k3")
                .map(|c| c.username.as_str()),
            Some("carol")
        );
        assert!(c
            .warnings
            .iter()
            .any(|w| w.contains("share a key-auth key")));
    }

    fn hit_with_key(c: &Compiled, path: &str, key: &str) -> u16 {
        hit_as(c, path, Some(key))
    }

    /// Two APIs, each a service with its routes, both offering the plans
    /// gold and silver; a consumer bound to API a's service, one bound to
    /// b's, and an administrative consumer bound to none.
    fn bound_consumers(extra: Value) -> Compiled {
        let mut v = json!({
            "upstreams": [{"id": "u1", "nodes": {"a:80": 1}}],
            "services": [
                {"id": "svc-a", "upstream_id": "u1", "plugins": {"key-auth": {}}},
                {"id": "svc-b", "upstream_id": "u1", "plugins": {"key-auth": {}}}
            ],
            "routes": [
                {"id": "a", "uri": "/a", "service_id": "svc-a"},
                {"id": "b-gold", "uri": "/b-gold", "service_id": "svc-b",
                 "plugins": {"consumer-restriction": {"type": "consumer_group_id", "whitelist": ["gold"]}}},
                {"id": "b-silver", "uri": "/b-silver", "service_id": "svc-b",
                 "plugins": {"consumer-restriction": {"type": "consumer_group_id", "whitelist": ["silver"]}}},
                {"id": "b-open", "uri": "/b-open", "service_id": "svc-b"},
                {"id": "loose", "uri": "/loose", "upstream_id": "u1", "plugins": {"key-auth": {}}}
            ],
            "consumer_groups": [
                {"id": "gold", "plugins": {"limit-count": {"count": 100, "time_window": 60}}},
                {"id": "silver", "plugins": {"limit-count": {"count": 10, "time_window": 60}}}
            ],
            "consumers": [
                {"username": "dev-a", "group_id": "gold", "labels": {"_fuseone_service": "svc-a"},
                 "plugins": {"key-auth": {"key": "key-a"}}},
                {"username": "dev-b", "group_id": "gold", "labels": {"_fuseone_service": "svc-b"},
                 "plugins": {"key-auth": {"key": "key-b"}}},
                {"username": "admin-app", "group_id": "gold", "labels": {"team": "ops"},
                 "plugins": {"key-auth": {"key": "key-admin"}}}
            ]
        });
        if let (Some(base), Value::Object(more)) = (v.as_object_mut(), extra) {
            for (k, val) in more {
                base.insert(k, val);
            }
        }
        compile(&snapshot(v), 1)
    }

    /// The data plane announces the binding to the control plane, which
    /// then sends it bound consumers: announcing it means enforcing it.
    #[test]
    fn announcing_the_binding_means_enforcing_it() {
        assert_eq!(plugins::CAPABILITIES, [plugins::SERVICE_BINDING_CAPABILITY]);
        let c = bound_consumers(json!({}));
        assert_eq!(hit_with_key(&c, "/a", "key-a"), 0);
        for other in ["/b-gold", "/b-open", "/loose"] {
            assert_eq!(hit_with_key(&c, other, "key-a"), 403, "{other}");
        }
    }

    #[test]
    fn a_consumer_bound_to_a_service_reaches_only_that_service() {
        let c = bound_consumers(json!({}));
        assert_eq!(hit_with_key(&c, "/a", "key-a"), 0, "its own API");
        assert_eq!(
            hit_with_key(&c, "/b-gold", "key-a"),
            403,
            "another API, the same plan"
        );
        assert_eq!(
            hit_with_key(&c, "/b-silver", "key-a"),
            403,
            "another API, another plan"
        );
        assert_eq!(
            hit_with_key(&c, "/b-open", "key-a"),
            403,
            "another API, key-auth alone"
        );
        assert_eq!(
            hit_with_key(&c, "/loose", "key-a"),
            403,
            "a route of no service"
        );
        assert_eq!(hit_with_key(&c, "/b-gold", "key-b"), 0, "b's consumer on b");
        assert_eq!(hit_with_key(&c, "/a", "key-b"), 403, "b's consumer on a");
    }

    #[test]
    fn consumers_bound_to_no_service_keep_their_access() {
        let c = bound_consumers(json!({}));
        for path in ["/a", "/b-gold", "/b-open", "/loose"] {
            assert_eq!(hit_with_key(&c, path, "key-admin"), 0, "{path}");
        }
        assert_eq!(
            hit_with_key(&c, "/b-silver", "key-admin"),
            403,
            "its plan, not the route's"
        );
        assert_eq!(hit_with_key(&c, "/a", "unknown"), 401);
    }

    #[test]
    fn the_binding_is_kept_whatever_plugins_the_consumer_or_route_carry() {
        // The consumer's plugins override the route's by name: one that
        // would allow it does not lift the binding.
        let c = bound_consumers(json!({"consumers": [
            {"username": "dev-a", "labels": {"_fuseone_service": "svc-a"}, "plugins": {
                "key-auth": {"key": "key-a"},
                "consumer-restriction": {"whitelist": ["dev-a"]}}}
        ]}));
        assert_eq!(hit_with_key(&c, "/a", "key-a"), 0);
        assert_eq!(hit_with_key(&c, "/b-gold", "key-a"), 403);
        assert_eq!(hit_with_key(&c, "/b-open", "key-a"), 403);
    }

    #[test]
    fn the_binding_holds_wherever_the_consumer_is_identified() {
        // identified by a global rule, on a route of another API without
        // any plugin of its own
        let global = bound_consumers(json!({
            "routes": [
                {"id": "a", "uri": "/a", "service_id": "svc-a"},
                {"id": "b-bare", "uri": "/b-bare", "service_id": "svc-b"}
            ],
            "services": [
                {"id": "svc-a", "upstream_id": "u1"},
                {"id": "svc-b", "upstream_id": "u1"}
            ],
            "global_rules": [{"id": "g", "plugins": {"key-auth": {}}}]
        }));
        assert_eq!(hit_with_key(&global, "/a", "key-a"), 0);
        assert_eq!(hit_with_key(&global, "/b-bare", "key-a"), 403);
        // identified by a platform flow, pre or post
        for stage in ["pre", "post"] {
            let flow = bound_consumers(json!({
                "routes": [
                    {"id": "a", "uri": "/a", "service_id": "svc-a"},
                    {"id": "b-bare", "uri": "/b-bare", "service_id": "svc-b"}
                ],
                "services": [
                    {"id": "svc-a", "upstream_id": "u1"},
                    {"id": "svc-b", "upstream_id": "u1"}
                ],
                "platform_flows": [{"id": "f", "stage": stage, "plugins": {"key-auth": {}}}]
            }));
            assert_eq!(hit_with_key(&flow, "/a", "key-a"), 0, "{stage}");
            assert_eq!(hit_with_key(&flow, "/b-bare", "key-a"), 403, "{stage}");
        }
    }

    #[test]
    fn routes_know_whether_to_read_the_request_body() {
        let reader = |n: u64| json!({"tag": "r", "request_body": n});
        let c = compile(
            &snapshot(json!({
                "routes": [
                    {"id": "own", "uri": "/own", "upstream_id": "u1",
                     "plugins": {"test-recorder": reader(10)}},
                    {"id": "plain", "uri": "/plain", "upstream_id": "u1"},
                    {"id": "auth", "uri": "/auth", "upstream_id": "u1", "plugins": {"key-auth": {}}}
                ],
                "upstreams": [{"id": "u1", "nodes": {"a:80": 1}}],
                "consumers": [{"username": "ann", "plugins": {
                    "key-auth": {"key": "k"}, "test-recorder": reader(30)}}],
                "global_rules": [{"id": "g", "plugins": {"test-recorder-b": reader(20)}}]
            })),
            1,
        );
        assert_eq!(
            route(&c, "/own").body_limit,
            Some(20),
            "route and global rules"
        );
        assert_eq!(route(&c, "/plain").body_limit, Some(20), "global rules");
        assert_eq!(
            route(&c, "/auth").body_limit,
            Some(30),
            "a consumer's plugins may run"
        );
    }

    #[test]
    fn routes_and_flows_know_whether_they_read_graphql_variables() {
        let op = json!([["graphql_operation", "==", "query"]]);
        let mock = json!({"mocking": {"response_example": "$graphql_name"}});
        let snap = |extra: Value| {
            let mut v = json!({
                "routes": [
                    {"id": "m", "uri": "/m", "upstream_id": "u1", "vars": op},
                    {"id": "p", "uri": "/p", "upstream_id": "u1", "plugins": mock},
                    {"id": "plain", "uri": "/plain", "upstream_id": "u1",
                     "vars": [["http_x_graphql_name", "==", "1"]]},
                    {"id": "auth", "uri": "/auth", "upstream_id": "u1", "plugins": {"key-auth": {}}}
                ],
                "upstreams": [{"id": "u1", "nodes": {"a:80": 1}}],
                "platform_flows": [
                    {"id": "fv", "uris": ["/f"], "vars": op},
                    {"id": "fp", "uris": ["/g"], "plugins": mock}
                ]
            });
            v.as_object_mut()
                .unwrap()
                .extend(extra.as_object().unwrap().clone());
            compile(&snapshot(v), 1)
        };
        let c = snap(json!({}));
        let flags = |c: &Compiled, path| {
            let r = route(c, path);
            (r.graphql, r.graphql_body)
        };
        assert_eq!(flags(&c, "/m"), (true, true));
        assert_eq!(flags(&c, "/p"), (false, true));
        assert_eq!(flags(&c, "/plain"), (false, false));
        assert_eq!(flags(&c, "/auth"), (false, false));
        let f: Vec<_> = c
            .flows
            .iter()
            .map(|f| (f.id.as_str(), f.graphql, f.graphql_body))
            .collect();
        assert_eq!(f, [("fp", false, true), ("fv", true, true)]);
        assert!(c.has_graphql);
        // global rules reach every route; consumers, those behind an auth plugin
        let c = snap(json!({"global_rules": [{"id": "g", "plugins": mock}]}));
        assert_eq!(flags(&c, "/plain"), (false, true));
        let c = snap(json!({"consumers": [{"username": "ann", "plugins": {
            "key-auth": {"key": "k"}, "mocking": {"response_example": "$graphql_operation"}}}]}));
        assert_eq!(flags(&c, "/plain"), (false, false));
        assert_eq!(flags(&c, "/auth"), (false, true));
        assert!(c.consumer_graphql);
        // none at all: no request is looked at for them
        let c = compile(
            &snapshot(
                json!({"routes": [{"id": "plain", "uri": "/plain", "upstream_id": "u1"}],
                             "upstreams": [{"id": "u1", "nodes": {"a:80": 1}}]}),
            ),
            1,
        );
        assert!(!c.has_graphql);
    }

    #[test]
    fn platform_flows_are_compiled_in_order_and_read_bodies() {
        let reader = |n: u64| json!({"tag": "r", "request_body": n});
        let c = compile(
            &snapshot(json!({
                "routes": [{"id": "plain", "uri": "/plain", "upstream_id": "u1"},
                           {"id": "x", "uri": "/x/*", "upstream_id": "u1"}],
                "upstreams": [{"id": "u1", "nodes": {"a:80": 1}}],
                "consumers": [{"username": "ann", "plugins": {
                    "key-auth": {"key": "k"}, "test-recorder": reader(30)}}],
                "platform_flows": [
                    {"id": "b", "methods": ["POST"], "plugins": {"test-recorder": reader(10)}},
                    {"id": "a", "stage": "post", "plugins": {}},
                    {"id": "auth", "priority": 5, "uris": ["/x/*"], "plugins": {"key-auth": {}}},
                    {"id": "off", "status": 0, "plugins": {"nope": {}}},
                    {"id": "bad", "priority": -1, "stage": "middle", "plugins": {}}
                ]
            })),
            1,
        );
        let ids: Vec<_> = c.flows.iter().map(|f| f.id.as_str()).collect();
        assert_eq!(ids, ["auth", "a", "b", "bad"]);
        assert!(c.flows[1].post && !c.flows[2].post);
        assert!(c.flows[0].router.is_some() && c.flows[1].router.is_none());
        assert!(c.flows[3]
            .error
            .as_deref()
            .unwrap()
            .contains("unknown stage"));
        assert!(c
            .warnings
            .iter()
            .any(|w| w.starts_with("platform flow bad:")));
        // a route's own limit leaves flows out: it depends on the request
        assert_eq!(route(&c, "/plain").body_limit, None);
        let limit = |method: &str, path: &str| {
            use crate::plugins::{testutil::Req, PluginCtx};
            let mut req = Req::get(path);
            req.method = method.to_string();
            let ctx = PluginCtx::default();
            let flows = c.flows_for(&req.info(), &ctx);
            c.body_limit(route(&c, path), &flows)
        };
        assert_eq!(
            limit("GET", "/plain"),
            None,
            "no flow reading bodies applies"
        );
        assert_eq!(limit("POST", "/plain"), Some(10), "flow b applies");
        // where a flow authenticates, consumers' plugins may run
        assert_eq!(limit("GET", "/x/1"), Some(30));
    }

    #[test]
    fn waf_profiles_bind_by_flow_then_route_then_service() {
        use crate::plugins::testutil::Req;
        crate::waf::install_test_rules();
        let c = compile(
            &snapshot(json!({
                "waf_profiles": [
                    {"id": "strict", "mode": "block", "routes": ["r1", "both"]},
                    {"id": "watch", "services": ["s"], "routes": ["both"]},
                    {"id": "broken", "paranoia_level": 9, "routes": ["bad"]},
                    {"id": "idle"}
                ],
                "services": [{"id": "s", "upstream_id": "u"}],
                "platform_flows": [{"id": "edge", "uris": ["/edge/*"],
                                    "plugins": {"waf": {"profile": "strict"}}}],
                "routes": [
                    {"id": "svc", "uri": "/svc", "service_id": "s"},
                    {"id": "r1", "uri": "/r1", "service_id": "s"},
                    {"id": "edge", "uri": "/edge/*", "service_id": "s"},
                    {"id": "none", "uri": "/none", "upstream_id": "u"},
                    {"id": "both", "uri": "/both", "upstream_id": "u"},
                    {"id": "bad", "uri": "/bad", "upstream_id": "u"},
                    {"id": "entry", "uri": "/entry", "upstream_id": "u",
                     "plugins": {"waf": {"profile": "strict"}}}
                ],
                "upstreams": [{"id": "u", "nodes": {"up:80": 1}}]
            })),
            1,
        );
        assert!(c.has_waf);
        let profile = |path: &str| {
            let r = route(&c, path);
            let mut req = Req::get(path);
            req.route_id = r.id.clone();
            let ctx = crate::plugins::PluginCtx::default();
            let flows = c.flows_for(&req.info(), &ctx);
            c.waf(r, &flows).map(|w| w.profile().to_string())
        };
        assert_eq!(profile("/svc").as_deref(), Some("watch"), "the service's");
        assert_eq!(
            profile("/r1").as_deref(),
            Some("strict"),
            "the route's wins"
        );
        assert_eq!(
            profile("/edge/x").as_deref(),
            Some("strict"),
            "a flow's wins"
        );
        assert_eq!(profile("/none"), None);
        // a binding that cannot be honored fails closed
        for (path, why) in [
            ("/both", "bound to WAF profiles strict and watch"),
            ("/bad", "waf profile broken: paranoia_level 9"),
            ("/entry", "the waf entry belongs to platform flows"),
        ] {
            let e = route(&c, path).error.clone().unwrap_or_default();
            assert!(e.contains(why), "{path}: {e}");
        }
        assert!(route(&c, "/svc").error.is_none());
        assert!(c.warnings.iter().any(|w| w.contains("waf profile broken")));

        // a flow naming a profile that does not exist is not served
        let c = compile(
            &snapshot(json!({
                "platform_flows": [{"id": "f", "plugins": {"waf": {"profile": "nope"}}}],
                "routes": [{"id": "r", "uri": "/r", "upstream_id": "u"}],
                "upstreams": [{"id": "u", "nodes": {"up:80": 1}}]
            })),
            1,
        );
        assert!(c.flows[0]
            .error
            .as_deref()
            .unwrap_or_default()
            .contains("waf profile nope not found"));
    }

    /// WAF-02: a reload compiles only the profiles whose rules changed, and
    /// keeps no engine a route or flow does not use.
    #[test]
    fn reloads_compile_only_the_profiles_whose_rules_changed() {
        let (rules, _dir) = crate::waf::test_rules_on_this_thread();
        let at = |uri: &str, active: Value| {
            snapshot(json!({
                "waf_profiles": [
                    active,
                    {"id": "idle", "paranoia_level": 2},
                    {"id": "broken", "directives": "SecNoSuchDirective on"}
                ],
                "routes": [{"id": "r", "uri": uri, "upstream_id": "u"}],
                "upstreams": [{"id": "u", "nodes": {"up:80": 1}}]
            }))
        };
        let active = json!({"id": "active", "mode": "block", "routes": ["r"]});
        let engine = |c: &Compiled| c.routes[0].waf.clone().expect("the route's profile");
        let mut c = compile(&at("/v0", active.clone()), 1);
        assert_eq!(rules.compiles(), 3, "each profile is checked once");
        assert!(c.warnings.iter().any(|w| w.contains("waf profile broken")));
        let first = engine(&c);
        for i in 1..=10 {
            let next = compile(&at(&format!("/v{i}"), active.clone()), 1 + i);
            assert!(Arc::ptr_eq(&first, &engine(&next)));
            assert!(
                next.warnings
                    .iter()
                    .any(|w| w.contains("waf profile broken")),
                "a profile that does not compile is still reported"
            );
            c = next;
        }
        assert_eq!(rules.compiles(), 3, "a URI change compiles no profile");
        assert_eq!(c.routes[0].meta.uris, ["/v10"]);

        // renamed and described, the rules are the same
        let relabeled = json!({"id": "active", "mode": "block", "routes": ["r"],
                               "name": "Active", "desc": "renamed"});
        c = compile(&at("/v0", relabeled), 20);
        assert!(Arc::ptr_eq(&first, &engine(&c)));
        assert_eq!(rules.compiles(), 3);

        let changed = json!({"id": "active", "mode": "block", "routes": ["r"],
                             "paranoia_level": 3});
        c = compile(&at("/v0", changed.clone()), 21);
        assert_eq!(rules.compiles(), 4, "a change to its rules compiles it");
        let second = engine(&c);
        assert!(!Arc::ptr_eq(&first, &second));
        let gone = Arc::downgrade(&first);
        drop(first);
        assert!(gone.upgrade().is_none(), "the replaced engine is released");

        // removed, its engine goes with the last snapshot using it
        let removed = Arc::downgrade(&second);
        drop(second);
        c = compile(
            &snapshot(json!({
                "waf_profiles": [{"id": "idle", "paranoia_level": 2}],
                "routes": [{"id": "r", "uri": "/v0", "upstream_id": "u"}],
                "upstreams": [{"id": "u", "nodes": {"up:80": 1}}]
            })),
            22,
        );
        assert!(c.routes[0].waf.is_none());
        assert!(removed.upgrade().is_none(), "a removed profile is released");
        assert_eq!(rules.compiles(), 4);
        assert_eq!(
            rules.known(),
            1,
            "only the profiles in the snapshot are remembered"
        );

        // put back, it is compiled again
        compile(&at("/v0", changed), 23);
        assert_eq!(rules.compiles(), 6, "the removed ones are new again");
    }
}
