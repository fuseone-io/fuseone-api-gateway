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
    /// Set when the route cannot be served safely. The route stays in the
    /// router and answers 503, so its traffic never falls through to a
    /// broader route that lacks its plugins.
    pub error: Option<String>,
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
            Some(e) => e.eval(&|name| crate::vars::get(name, req, ctx).map(|v| v.into_owned())),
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
            Some(e) => e.eval(&|name| crate::vars::get(name, req, ctx).map(|v| v.into_owned())),
            None => true,
        }
    }
}

impl Compiled {
    /// The platform flows that apply to a request, in the order they run.
    pub fn flows_for(
        &self,
        req: &crate::plugins::RequestInfo,
        ctx: &crate::plugins::PluginCtx,
    ) -> Vec<&CompiledFlow> {
        self.flows.iter().filter(|f| f.applies(req, ctx)).collect()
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
}

pub struct Compiled {
    pub revision: u64,
    pub router: Router,
    pub routes: Vec<CompiledRoute>,
    /// Plugins of all global rules, rule by rule, each rule by priority.
    pub global: Vec<PluginRef>,
    /// Set when a global rule cannot be built: every request answers 503.
    pub global_error: Option<String>,
    /// Enabled platform flows, in the order they run.
    pub flows: Vec<CompiledFlow>,
    pub consumers: Consumers,
    /// Downstream TLS certificates by SNI.
    pub tls: CertStore,
    /// Problems found while compiling, for logs and the status endpoint.
    pub warnings: Vec<String>,
    /// Plugin metadata by plugin name.
    pub plugin_metadata: Arc<HashMap<String, Value>>,
    /// The most request body consumers' plugins read.
    pub consumer_body_limit: Option<usize>,
    /// Compiled protos by id, for grpc-transcode.
    pub protos: plugins::transform::grpc_transcode::proto::Protos,
    /// Stream (layer 4) routes.
    pub stream: crate::stream::Routes,
    /// Whether a route or flow binds a WAF profile.
    pub has_waf: bool,
}

/// Profiles by id, compiled or not.
type Profiles = HashMap<String, Result<Arc<crate::waf::Waf>, String>>;

/// The profile a platform flow's `waf` entry binds, if it is not disabled.
fn waf_entry(
    conf: Option<Value>,
    profiles: &Profiles,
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
    profiles: &Profiles,
    errors: &mut Vec<String>,
) -> Option<Arc<crate::waf::Waf>> {
    match profiles.get(id) {
        Some(Ok(waf)) => Some(waf.clone()),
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
        profiles: &Profiles,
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
    let profiles = crate::waf::compile_profiles(&s.waf_profiles);
    let bindings = WafBindings::new(s);
    for (id, p) in &profiles {
        if let Err(e) = p {
            warnings.push(format!("waf profile {id}: {e}"));
        }
    }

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
            error,
        });
    }

    // Global rules, in order.
    let mut global = Vec::new();
    let mut global_errors = Vec::new();
    for rule in &s.global_rules {
        let mut errors = Vec::new();
        let owner = |_: &str| format!("global_rule:{}", rule.id);
        global.extend(build_chain(
            &rule.plugins,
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

    let flows = compile_flows(s, &upstreams, &profiles, &mut warnings);
    let consumers = compile_consumers(s, &upstreams, &mut warnings);

    // Which routes read the request body: their own plugins, global rules,
    // and, behind an auth plugin, any consumer's. Platform flows add theirs
    // per request, where they apply (Compiled::body_limit).
    let global_limit = body_limit(&global);
    let consumer_limit = consumers
        .by_name
        .values()
        .filter_map(|c| body_limit(&c.plugins))
        .max();
    for r in &mut routes {
        let auth = r.plugins.iter().any(|p| p.is_auth());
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
    let stream = crate::stream::compile(s, &upstreams, &services, &mut warnings);

    Compiled {
        has_waf: routes.iter().any(|r| r.waf.is_some()) || flows.iter().any(|f| f.waf.is_some()),
        protos,
        stream,
        consumer_body_limit: consumer_limit,
        revision,
        router: Router::new(&specs),
        routes,
        global,
        global_error,
        flows,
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

fn compile_flows(
    s: &Snapshot,
    upstreams: &plugins::Upstreams,
    profiles: &Profiles,
    warnings: &mut Vec<String>,
) -> Vec<CompiledFlow> {
    let mut enabled: Vec<_> = s.platform_flows.iter().filter(|f| f.enabled()).collect();
    enabled.sort_by(|a, b| b.priority.cmp(&a.priority).then_with(|| a.id.cmp(&b.id)));
    enabled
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
            let waf = waf_entry(set.remove("waf"), profiles, &mut errors);
            let plugins = build_chain(&set, owner, |_| false, upstreams, &mut errors);
            let conditional = !(f.uris.is_empty() && f.hosts.is_empty() && f.methods.is_empty());
            let router = conditional.then(|| {
                let uris = if f.uris.is_empty() {
                    vec!["/*".to_string()]
                } else {
                    f.uris.clone()
                };
                Router::new(&[RouteSpec {
                    index: 0,
                    uris,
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
            CompiledFlow {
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
        .collect()
}

fn compile_consumers(
    s: &Snapshot,
    upstreams: &plugins::Upstreams,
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
        });
        index.by_name.insert(c.username.clone(), consumer.clone());
        for (name, conf) in c.plugins.iter().filter(|(n, _)| is_auth(n)) {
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
        use crate::plugins::{testutil::Req, PluginCtx};
        let r = route(c, path);
        let mut req = Req::get(path);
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
}
