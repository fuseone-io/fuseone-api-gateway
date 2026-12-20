//! Compiles a configuration snapshot into what the request path uses: the
//! router, each route's plugin chain and balancer, and the consumer index.

use crate::config::{Snapshot, Upstream};
use crate::lb::Balancer;
use crate::plugins::{self, BuildError, Consumers, Plugin};
use crate::router::{RouteSpec, Router};
use serde_json::{Map, Value};
use std::collections::HashMap;
use std::sync::Arc;

pub struct CompiledRoute {
    pub id: String,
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
    pub consumers: Consumers,
    /// Problems found while compiling, for logs and the status endpoint.
    pub warnings: Vec<String>,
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

    let mut specs = Vec::new();
    let mut routes = Vec::new();
    for r in s.routes.iter().filter(|r| r.enabled()) {
        let service = match r.service_id.as_deref() {
            Some(id) => match services.get(id) {
                Some(svc) => Some(*svc),
                None => {
                    warnings.push(format!("route {}: service {id} not found", r.id));
                    None
                }
            },
            None => None,
        };
        let mut errors = Vec::new();
        if r.service_id.is_some() && service.is_none() {
            errors.push("service not found".to_string());
        }

        // Plugins: the service's, overridden by the route's.
        let mut merged: Map<String, Value> = service.map(|s| s.plugins.clone()).unwrap_or_default();
        for (k, v) in &r.plugins {
            merged.insert(k.clone(), v.clone());
        }
        let mut chain: Vec<Box<dyn Plugin>> = Vec::new();
        for (name, conf) in &merged {
            if conf
                .get("_meta")
                .and_then(|m| m.get("disable"))
                .and_then(Value::as_bool)
                == Some(true)
            {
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
            plugins: chain,
            balancer,
            error,
        });
    }

    let mut consumers = Consumers::default();
    for c in &s.consumers {
        if let Some(key) = c
            .plugins
            .get("key-auth")
            .and_then(|k| k.get("key"))
            .and_then(Value::as_str)
        {
            if let Some(prev) = consumers
                .by_api_key
                .insert(key.to_string(), c.username.clone())
            {
                warnings.push(format!(
                    "consumers {prev} and {} share a key-auth key",
                    c.username
                ));
            }
        }
    }

    Compiled {
        revision,
        router: Router::new(&specs),
        routes,
        consumers,
        warnings,
    }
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
            c.consumers.by_api_key.get("k3").map(String::as_str),
            Some("carol")
        );
        assert!(c
            .warnings
            .iter()
            .any(|w| w.contains("share a key-auth key")));
    }
}
