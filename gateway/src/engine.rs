//! Compiles a configuration snapshot into what the request path uses: the
//! router, each route's plugin chain and balancer, and the consumer index.

use crate::config::{PluginSet, Snapshot, Upstream};
use crate::lb::Balancer;
use crate::plugins::{self, BuildError, Consumer, Consumers, Plugin, AUTH_PLUGINS};
use crate::router::{RouteSpec, Router};
use crate::tls::CertStore;
use serde_json::{Map, Value};
use std::collections::HashMap;
use std::sync::Arc;

pub struct CompiledRoute {
    pub id: String,
    pub service_id: Option<String>,
    /// Route, plugin config and service plugins merged, by descending priority.
    pub plugins: Vec<Box<dyn Plugin>>,
    pub balancer: Option<Arc<Balancer>>,
    /// Set when the route cannot be served safely. The route stays in the
    /// router and answers 503, so its traffic never falls through to a
    /// broader route that lacks its plugins.
    pub error: Option<String>,
}

pub struct Compiled {
    pub revision: u64,
    pub router: Router,
    pub routes: Vec<CompiledRoute>,
    /// Plugins of all global rules, rule by rule, each rule by priority.
    pub global: Vec<Box<dyn Plugin>>,
    /// Set when a global rule cannot be built: every request answers 503.
    pub global_error: Option<String>,
    pub consumers: Consumers,
    /// Downstream TLS certificates by SNI.
    pub tls: CertStore,
    /// Problems found while compiling, for logs and the status endpoint.
    pub warnings: Vec<String>,
}

fn disabled(conf: &Value) -> bool {
    conf.get("_meta")
        .and_then(|m| m.get("disable"))
        .and_then(Value::as_bool)
        == Some(true)
}

/// Builds the plugins of `set`, sorted by descending priority. Problems are
/// appended to `errors`.
fn build_chain(
    set: &Map<String, Value>,
    skip: impl Fn(&str) -> bool,
    errors: &mut Vec<String>,
) -> Vec<Box<dyn Plugin>> {
    let mut chain: Vec<Box<dyn Plugin>> = Vec::new();
    for (name, conf) in set {
        if skip(name) || disabled(conf) {
            continue;
        }
        match plugins::build(name, conf) {
            Ok(Some(p)) => chain.push(p),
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
    let mut warnings = Vec::new();
    let upstreams: HashMap<&str, &Upstream> = s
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
        let chain = build_chain(&merged, |_| false, &mut errors);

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
        let balancer = match upstream {
            Some(up) => match Balancer::new(up) {
                Ok(b) => Some(Arc::new(b)),
                Err(e) => {
                    errors.push(e);
                    None
                }
            },
            None => {
                errors.push("no upstream".into());
                None
            }
        };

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
            service_id: r.service_id.clone(),
            plugins: chain,
            balancer,
            error,
        });
    }

    // Global rules, in order.
    let mut global = Vec::new();
    let mut global_errors = Vec::new();
    for rule in &s.global_rules {
        let mut errors = Vec::new();
        global.extend(build_chain(&rule.plugins, |_| false, &mut errors));
        global_errors.extend(
            errors
                .into_iter()
                .map(|e| format!("global rule {}: {e}", rule.id)),
        );
    }
    warnings.extend(global_errors.iter().cloned());
    let global_error = (!global_errors.is_empty()).then(|| global_errors.join("; "));

    let consumers = compile_consumers(s, &mut warnings);
    let tls = CertStore::compile(&s.ssls, &mut warnings);

    Compiled {
        revision,
        router: Router::new(&specs),
        routes,
        global,
        global_error,
        consumers,
        tls,
        warnings,
    }
}

/// Each consumer gets its group's plugins overridden by its own (auth
/// credentials excluded), and its credentials go to the auth indexes.
fn compile_consumers(s: &Snapshot, warnings: &mut Vec<String>) -> Consumers {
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
        let plugins = build_chain(&merged, is_auth, &mut errors);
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
        assert_eq!(a.balancer.as_ref().unwrap().pick().host, "one");
        let names: Vec<_> = a.plugins.iter().map(|p| p.name()).collect();
        assert_eq!(names, vec!["key-auth", "limit-count"], "sorted by priority");
        assert_eq!(
            route(&c, "/b").balancer.as_ref().unwrap().pick().host,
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
}
