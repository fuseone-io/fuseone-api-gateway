// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Configuration model, compatible with the APISIX 3.x Admin API resources
//! (routes, services, upstreams, consumers) so that both gateways can be fed
//! from the same source during the migration.

use serde::de::{self, Deserializer};
use serde::Deserialize;
use serde_json::{Map, Value};
use std::collections::BTreeMap;
use std::sync::Arc;

/// A full configuration snapshot.
#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default)]
pub struct Snapshot {
    pub routes: Vec<Route>,
    pub services: Vec<Service>,
    pub upstreams: Vec<Upstream>,
    pub consumers: Vec<Consumer>,
    pub plugin_configs: Vec<PluginSet>,
    pub global_rules: Vec<PluginSet>,
    pub consumer_groups: Vec<PluginSet>,
    pub ssls: Vec<Ssl>,
    pub plugin_metadata: Vec<PluginMetadata>,
    /// Secret managers (`vault/1`, `aws/1`, `gcp/1`...), for the
    /// `$secret://` references of plugin settings (see `secrets`).
    pub secrets: Vec<SecretManager>,
    /// Policies run around every matching route (see [`PlatformFlow`]).
    pub platform_flows: Vec<PlatformFlow>,
    /// Protocol buffer definitions (the APISIX `protos` resource), for
    /// grpc-transcode.
    pub protos: Vec<ProtoDef>,
    /// Layer 4 routes: TCP connections proxied by the port they arrive on
    /// (see `stream`).
    pub stream_routes: Vec<StreamRoute>,
    /// Web application firewall profiles, bound to routes, services and
    /// platform flows by their `waf` entry (see `waf`).
    pub waf_profiles: Vec<WafProfile>,
    /// Named lists (IPs, countries, strings) plugin settings reference as
    /// `$list://<id>` (see `lists`).
    pub lists: Vec<NamedList>,
    /// The plan kinds a control plane projects for streams that announce
    /// `api-plans` (see `plans`). Absent from other snapshots; present,
    /// even empty, they are checked as one set.
    pub plan_manifests: Option<Vec<Value>>,
    pub plans: Option<Vec<Value>>,
    pub plan_access: Option<Vec<Value>>,
    /// The control plane revision and access generation the plan kinds are
    /// of: set by the control plane follower, never read from the JSON.
    #[serde(skip)]
    pub access_pair: Option<crate::plans::Pair>,
    /// The environment the plan kinds are of, which scopes plan counters:
    /// set by the control plane follower.
    #[serde(skip)]
    pub access_environment: String,
    /// What the JSON holds of the plans that can only be refused before
    /// secret references are resolved (a password written in clear).
    #[serde(skip)]
    pub plan_errors: Vec<String>,
}

/// A named list: values plugin settings reference as `$list://<id>`, so a
/// set of addresses (or countries, or strings) is kept in one place. Not an
/// APISIX resource.
#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default)]
pub struct NamedList {
    #[serde(deserialize_with = "id_string")]
    pub id: String,
    pub name: Option<String>,
    pub desc: Option<String>,
    /// `ip` (addresses and CIDR networks), `country` (ISO 3166 codes) or
    /// `string`.
    pub kind: String,
    pub items: Vec<ListItem>,
}

#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default)]
pub struct ListItem {
    pub value: String,
    pub comment: Option<String>,
}

/// How the web application firewall inspects the requests bound to it: the
/// gateway's rule set (`--waf-rules`), tuned. It binds the routes and
/// services it names; platform flows bind it with a `waf` entry. Not an
/// APISIX resource.
#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default)]
pub struct WafProfile {
    #[serde(deserialize_with = "id_string")]
    pub id: String,
    pub name: Option<String>,
    pub desc: Option<String>,
    /// `detect` (default): log what the rules matched and let the request
    /// through. `block`: answer with the interrupting rule's status.
    pub mode: Option<String>,
    /// The OWASP Core Rule Set paranoia level, 1 (default) to 4.
    pub paranoia_level: Option<u8>,
    /// Core Rule Set groups left out, by number: 933 (PHP), 944 (Java)...
    pub exclude: Vec<u16>,
    /// Rules left out, by id or range (`942100`, `942100-942199`).
    pub remove_rules: Vec<String>,
    /// Whether responses (status, headers, body) are inspected too, for
    /// detection only. Off, no response rule runs.
    pub response: bool,
    /// Most request body bytes inspected; 1 MiB by default.
    pub body_limit: Option<usize>,
    /// SecLang directives run after the rule set: exceptions
    /// (`SecRuleUpdateTargetById`...), custom rules. No `Include`.
    pub directives: Option<String>,
    /// Routes inspected, by id. A route named by no profile takes its
    /// service's.
    pub routes: Vec<String>,
    /// Services whose routes are inspected, by id.
    pub services: Vec<String>,
}

/// A stream route (the APISIX `stream_routes` resource): which TCP
/// connections it takes, by the gateway port and address they arrive on and
/// the client address, and where they go.
#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default)]
pub struct StreamRoute {
    #[serde(deserialize_with = "id_string")]
    pub id: String,
    pub name: Option<String>,
    /// Client address or CIDR.
    pub remote_addr: Option<String>,
    /// Gateway address or CIDR the connection arrived on.
    pub server_addr: Option<String>,
    pub server_port: Option<u16>,
    /// TLS server names: routes for TLS connections the gateway terminates.
    pub sni: Option<String>,
    pub snis: Vec<String>,
    pub tls_passthrough: Option<bool>,
    #[serde(deserialize_with = "opt_id_string")]
    pub service_id: Option<String>,
    #[serde(deserialize_with = "opt_id_string")]
    pub upstream_id: Option<String>,
    pub upstream: Option<Upstream>,
    pub plugins: Map<String, Value>,
    /// An xRPC protocol (redis, dubbo...): not supported.
    pub protocol: Option<Value>,
}

/// A `.proto` file's text, or a base64 `FileDescriptorSet` (`protoc
/// --include_imports --descriptor_set_out`), keyed by id.
#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default)]
pub struct ProtoDef {
    #[serde(deserialize_with = "id_string")]
    pub id: String,
    pub content: String,
}

/// A platform flow: plugins the platform runs on every request that matched
/// a route and meets the flow's conditions, before (`pre`) or after (`post`)
/// the route's own plugins. Routes cannot override nor disable them. Not an
/// APISIX resource: it comes from the control plane or a snapshot file.
#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default)]
pub struct PlatformFlow {
    #[serde(deserialize_with = "id_string")]
    pub id: String,
    pub name: Option<String>,
    pub desc: Option<String>,
    /// 1 enabled, 0 disabled. Defaults to enabled.
    pub status: Option<i64>,
    /// Higher runs first; ties by id.
    pub priority: i64,
    /// `pre` (default) or `post`.
    pub stage: Option<String>,
    /// Conditions, as on routes; empty means any.
    pub hosts: Vec<String>,
    pub uris: Vec<String>,
    pub methods: Vec<String>,
    pub vars: Option<Value>,
    pub plugins: Map<String, Value>,
}

impl PlatformFlow {
    pub fn enabled(&self) -> bool {
        self.status.unwrap_or(1) == 1
    }
}

/// A secret manager's settings (the APISIX `secrets` resource), keyed by
/// `<manager>/<id>`.
#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default)]
pub struct SecretManager {
    #[serde(deserialize_with = "id_string")]
    pub id: String,
    #[serde(flatten)]
    pub conf: Map<String, Value>,
}

/// A plugin's metadata (the APISIX `plugin_metadata` resource): settings
/// shared by every use of the plugin, keyed by the plugin's name.
#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default)]
pub struct PluginMetadata {
    #[serde(deserialize_with = "id_string")]
    pub id: String,
    #[serde(flatten)]
    pub conf: Map<String, Value>,
}

/// A TLS certificate (the APISIX `ssls` resource). Keys must be PEM: the
/// APISIX Admin API never returns them, so certificates reach the gateway
/// from a snapshot or a certificate directory.
#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default)]
pub struct Ssl {
    #[serde(deserialize_with = "id_string")]
    pub id: String,
    pub cert: Option<String>,
    pub key: Option<String>,
    pub certs: Vec<String>,
    pub keys: Vec<String>,
    pub snis: Vec<String>,
    pub sni: Option<String>,
    /// 1 enabled, 0 disabled. Defaults to enabled.
    pub status: Option<i64>,
    /// "server" (default) or "client" (upstream mTLS, not a listener cert).
    #[serde(rename = "type")]
    pub kind: Option<String>,
    /// Client certificate verification (mTLS).
    pub client: Option<Value>,
    pub ssl_protocols: Vec<String>,
}

impl Ssl {
    pub fn all_snis(&self) -> Vec<String> {
        let mut out = self.snis.clone();
        out.extend(self.sni.iter().cloned());
        out
    }
}

/// A named set of plugins: plugin configs, global rules and consumer groups
/// all share this shape.
#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default)]
pub struct PluginSet {
    #[serde(deserialize_with = "id_string")]
    pub id: String,
    pub plugins: Map<String, Value>,
}

#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default, remote = "Self")]
pub struct Route {
    /// The resource as written (see [`keeps_raw`]).
    #[serde(skip)]
    pub raw: Option<Arc<Value>>,
    #[serde(deserialize_with = "id_string")]
    pub id: String,
    pub name: Option<String>,
    pub uri: Option<String>,
    pub uris: Vec<String>,
    pub host: Option<String>,
    pub hosts: Vec<String>,
    pub methods: Vec<String>,
    pub priority: i64,
    #[serde(deserialize_with = "opt_id_string")]
    pub service_id: Option<String>,
    #[serde(deserialize_with = "opt_id_string")]
    pub upstream_id: Option<String>,
    pub upstream: Option<Upstream>,
    pub plugins: Map<String, Value>,
    #[serde(deserialize_with = "opt_id_string")]
    pub plugin_config_id: Option<String>,
    /// 1 enabled, 0 disabled (APISIX semantics). Defaults to enabled.
    pub status: Option<i64>,
    /// Expressions the request must meet (lua-resty-expr).
    pub vars: Option<Value>,
    pub remote_addr: Option<String>,
    pub remote_addrs: Vec<String>,
    /// A Lua function: not supported, the route fails closed.
    pub filter_func: Option<String>,
    /// Whether a WebSocket upgrade reaches the upstream; unset takes the
    /// service's, and neither set means no.
    pub enable_websocket: Option<bool>,
}

impl Route {
    pub fn enabled(&self) -> bool {
        self.status.unwrap_or(1) == 1
    }

    /// All URIs of the route (`uri` and `uris`).
    pub fn all_uris(&self) -> Vec<String> {
        let mut out: Vec<String> = self.uri.iter().cloned().collect();
        out.extend(self.uris.iter().cloned());
        out
    }

    /// All hosts of the route (`host` and `hosts`). Empty means any host.
    pub fn all_hosts(&self) -> Vec<String> {
        let mut out: Vec<String> = self.host.iter().cloned().collect();
        out.extend(self.hosts.iter().cloned());
        out
    }
}

#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default, remote = "Self")]
pub struct Service {
    /// The resource as written (see [`keeps_raw`]).
    #[serde(skip)]
    pub raw: Option<Arc<Value>>,
    #[serde(deserialize_with = "id_string")]
    pub id: String,
    pub name: Option<String>,
    #[serde(deserialize_with = "opt_id_string")]
    pub upstream_id: Option<String>,
    pub upstream: Option<Upstream>,
    pub plugins: Map<String, Value>,
    pub hosts: Vec<String>,
    /// The default of its routes' `enable_websocket`.
    pub enable_websocket: Option<bool>,
}

#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default)]
pub struct Upstream {
    #[serde(deserialize_with = "opt_id_string")]
    pub id: Option<String>,
    #[serde(rename = "type")]
    pub lb_type: Option<String>,
    /// `chash`: what the key is (`vars`, `header`, `cookie`, `consumer`,
    /// `vars_combinations`) and its name or template.
    pub hash_on: Option<String>,
    pub key: Option<String>,
    #[serde(deserialize_with = "nodes")]
    pub nodes: Vec<Node>,
    pub scheme: Option<String>,
    pub pass_host: Option<String>,
    pub upstream_host: Option<String>,
    pub timeout: Option<Timeout>,
    pub tls: Option<UpstreamTls>,
    /// Health checks (see [`crate::health`]).
    pub checks: Option<serde_json::Value>,
    /// Further nodes tried when connecting fails; negative or absent: one
    /// less than the nodes.
    pub retries: Option<i64>,
    /// Seconds after which no further node is tried; 0 or absent: no limit.
    pub retry_timeout: Option<f64>,
}

#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default)]
pub struct UpstreamTls {
    /// Verify the upstream certificate. APISIX defaults to false; this
    /// gateway verifies unless it is explicitly false.
    pub verify: Option<bool>,
}

#[derive(Debug, Clone, Deserialize, PartialEq)]
pub struct Node {
    pub host: String,
    pub port: u16,
    #[serde(default = "default_weight")]
    pub weight: u32,
}

fn default_weight() -> u32 {
    1
}

/// Timeouts in seconds, as in APISIX.
#[derive(Debug, Clone, Copy, Deserialize, PartialEq)]
pub struct Timeout {
    pub connect: f64,
    pub send: f64,
    pub read: f64,
}

#[derive(Debug, Clone, Default, Deserialize, PartialEq)]
#[serde(default, remote = "Self")]
pub struct Consumer {
    /// The resource as written (see [`keeps_raw`]).
    #[serde(skip)]
    pub raw: Option<Arc<Value>>,
    pub username: String,
    pub plugins: Map<String, Value>,
    #[serde(deserialize_with = "opt_id_string")]
    pub group_id: Option<String>,
    pub labels: BTreeMap<String, String>,
}

impl Consumer {
    /// APISIX sends the `custom_id` label upstream as X-Consumer-Custom-ID.
    pub fn custom_id(&self) -> Option<&str> {
        self.labels.get("custom_id").map(String::as_str)
    }
}

impl Snapshot {
    /// Parses a snapshot file: `{"routes": [...], "services": [...], ...}`.
    pub fn from_json(text: &str) -> Result<Self, String> {
        let mut s: Snapshot =
            serde_json::from_str(text).map_err(|e| format!("invalid snapshot: {e}"))?;
        s.plan_errors = crate::plans::policy::plain_secrets(s.plans.as_ref());
        Ok(s)
    }

    /// Removes the named plugins from every plugin map, as if they had never
    /// been configured. Lets a shadow data plane that reads the same config
    /// drop plugins it must not run, e.g. `proxy-mirror` pointing at itself.
    pub fn remove_plugins(&mut self, names: &[String]) {
        if names.is_empty() {
            return;
        }
        let maps = self
            .routes
            .iter_mut()
            .map(|r| &mut r.plugins)
            .chain(self.services.iter_mut().map(|s| &mut s.plugins))
            .chain(self.consumers.iter_mut().map(|c| &mut c.plugins))
            .chain(self.platform_flows.iter_mut().map(|f| &mut f.plugins))
            .chain(self.stream_routes.iter_mut().map(|r| &mut r.plugins))
            .chain(
                self.plugin_configs
                    .iter_mut()
                    .chain(&mut self.global_rules)
                    .chain(&mut self.consumer_groups)
                    .map(|p| &mut p.plugins),
            );
        for map in maps {
            for name in names {
                map.remove(name);
            }
        }
    }
}

/// Parses an APISIX Admin API list response (`{"total": n, "list": [{"value": {...}}]}`)
/// into the values it carries.
pub fn parse_admin_list<T: serde::de::DeserializeOwned>(body: &Value) -> Result<Vec<T>, String> {
    let list = match body.get("list") {
        Some(Value::Array(items)) => items,
        // APISIX answers an empty list as `{}` in some versions
        Some(Value::Object(m)) if m.is_empty() => return Ok(vec![]),
        None => return Ok(vec![]),
        Some(other) => return Err(format!("unexpected list type: {other}")),
    };
    list.iter()
        .map(|item| {
            let value = item.get("value").unwrap_or(item);
            serde_json::from_value(value.clone()).map_err(|e| format!("invalid resource: {e}"))
        })
        .collect()
}

// --- helpers -------------------------------------------------------------

/// Routes, services and consumers keep the JSON they were read from: opa
/// sends it to the policy (`with_route`, `with_service`, `with_consumer`) as
/// APISIX sends its stored copy. `#[serde(remote = "Self")]` turns the
/// derived implementation into an inherent `deserialize`, used here.
macro_rules! keeps_raw {
    ($($t:ident),*) => {$(
        impl<'de> Deserialize<'de> for $t {
            fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
                let raw = Value::deserialize(d)?;
                let mut out = $t::deserialize(&raw).map_err(de::Error::custom)?;
                out.raw = Some(Arc::new(raw));
                Ok(out)
            }
        }
    )*};
}
keeps_raw!(Route, Service, Consumer);

fn id_from_value(v: Value) -> Result<String, String> {
    match v {
        Value::String(s) => Ok(s),
        Value::Number(n) => Ok(n.to_string()),
        other => Err(format!("invalid id: {other}")),
    }
}

fn id_string<'de, D: Deserializer<'de>>(d: D) -> Result<String, D::Error> {
    id_from_value(Value::deserialize(d)?).map_err(de::Error::custom)
}

fn opt_id_string<'de, D: Deserializer<'de>>(d: D) -> Result<Option<String>, D::Error> {
    match Option::<Value>::deserialize(d)? {
        None | Some(Value::Null) => Ok(None),
        Some(v) => id_from_value(v).map(Some).map_err(de::Error::custom),
    }
}

/// APISIX accepts nodes as a map (`{"host:port": weight}`) or as a list of
/// `{host, port, weight}` objects.
fn nodes<'de, D: Deserializer<'de>>(d: D) -> Result<Vec<Node>, D::Error> {
    match Value::deserialize(d)? {
        Value::Null => Ok(vec![]),
        Value::Array(items) => items
            .into_iter()
            .map(|v| serde_json::from_value(v).map_err(de::Error::custom))
            .collect(),
        Value::Object(map) => {
            let sorted: BTreeMap<String, Value> = map.into_iter().collect();
            sorted
                .into_iter()
                .map(|(addr, weight)| {
                    let (host, port) = split_host_port(&addr).map_err(de::Error::custom)?;
                    let weight = weight
                        .as_u64()
                        .ok_or_else(|| de::Error::custom(format!("invalid weight for {addr}")))?
                        as u32;
                    Ok(Node { host, port, weight })
                })
                .collect()
        }
        other => Err(de::Error::custom(format!("invalid nodes: {other}"))),
    }
}

fn split_host_port(addr: &str) -> Result<(String, u16), String> {
    let (host, port) = addr
        .rsplit_once(':')
        .ok_or_else(|| format!("node without port: {addr}"))?;
    let port = port
        .parse()
        .map_err(|_| format!("invalid port in {addr}"))?;
    Ok((host.trim_matches(['[', ']']).to_string(), port))
}

#[cfg(test)]
mod tests {
    /// Plugins that hand the resource itself to another service (opa's
    /// with_route, with_service, with_consumer) send it as it was written,
    /// whichever way the configuration arrived.
    #[test]
    fn routes_services_and_consumers_keep_what_was_written() {
        let route = serde_json::json!({"id": 1, "uri": "/a", "desc": "d", "upstream": {"nodes": {"u:80": 1}}});
        let service = serde_json::json!({"id": "s", "name": "n", "labels": {"k": "v"}});
        let consumer = serde_json::json!({"username": "u", "desc": "x", "plugins": {"key-auth": {"key": "k"}}});
        let snap = Snapshot::from_json(
            &serde_json::json!({"routes": [route], "services": [service], "consumers": [consumer]})
                .to_string(),
        )
        .unwrap();
        assert_eq!(snap.routes[0].raw.as_deref(), Some(&route));
        assert_eq!(snap.routes[0].id, "1");
        assert_eq!(snap.services[0].raw.as_deref(), Some(&service));
        assert_eq!(snap.consumers[0].raw.as_deref(), Some(&consumer));
        let listed: Vec<Route> =
            parse_admin_list(&serde_json::json!({"list": [{"value": route}]})).unwrap();
        assert_eq!(listed[0].raw.as_deref(), Some(&route));
    }

    /// The console validates platform flows with the same examples
    /// (backend/internal/handler/platform_flow_test.go).
    #[test]
    fn platform_flow_contract() {
        let contract: Value =
            serde_json::from_str(include_str!("../tests/contract/platform_flows.json")).unwrap();
        let parse = |flow: &Value| {
            let mut flow = flow.clone();
            flow["id"] = Value::from("f");
            Snapshot::from_json(&serde_json::json!({ "platform_flows": [flow] }).to_string())
        };
        for flow in contract["accepted"].as_array().unwrap() {
            assert!(
                parse(flow).is_ok(),
                "refused {flow}: {:?}",
                parse(flow).err()
            );
        }
        for flow in contract["unparseable"].as_array().unwrap() {
            assert!(parse(flow).is_err(), "parsed {flow}");
        }
    }

    /// The console validates lists with the same examples
    /// (backend/internal/handler/list_test.go): accepted lists parse and
    /// expand, unusable ones parse but their references are refused.
    #[test]
    fn list_contract() {
        let contract: Value =
            serde_json::from_str(include_str!("../tests/contract/lists.json")).unwrap();
        let parse = |list: &Value| {
            let mut list = list.clone();
            list["id"] = Value::from("l");
            Snapshot::from_json(&serde_json::json!({ "lists": [list] }).to_string())
        };
        for list in contract["accepted"].as_array().unwrap() {
            let mut s = parse(list).unwrap_or_else(|e| panic!("refused {list}: {e}"));
            assert!(crate::lists::expand(&mut s).is_empty(), "unusable {list}");
        }
        for list in contract["unparseable"].as_array().unwrap() {
            assert!(parse(list).is_err(), "parsed {list}");
        }
        for list in contract["unusable"].as_array().unwrap() {
            let mut s = parse(list).unwrap_or_else(|e| panic!("refused {list}: {e}"));
            assert_eq!(crate::lists::expand(&mut s).len(), 1, "usable {list}");
        }
    }

    /// The console validates WAF profiles with the same examples
    /// (backend/internal/handler/waf_profile_test.go).
    #[test]
    fn waf_profile_contract() {
        crate::waf::install_test_rules();
        let contract: Value =
            serde_json::from_str(include_str!("../tests/contract/waf_profiles.json")).unwrap();
        let parse = |profile: &Value| {
            let mut profile = profile.clone();
            profile["id"] = Value::from("p");
            Snapshot::from_json(&serde_json::json!({ "waf_profiles": [profile] }).to_string())
        };
        let compiles = |s: &Snapshot| {
            crate::waf::compile_profiles(&s.waf_profiles)
                .get("p")
                .unwrap()
        };
        for p in contract["accepted"].as_array().unwrap() {
            let s = parse(p).unwrap_or_else(|e| panic!("refused {p}: {e:?}"));
            if let Err(e) = compiles(&s) {
                panic!("{p} does not compile: {e}");
            }
        }
        for p in contract["unparseable"].as_array().unwrap() {
            assert!(parse(p).is_err(), "parsed {p}");
        }
        for p in contract["invalid"].as_array().unwrap() {
            let s = parse(p).unwrap_or_else(|e| panic!("refused {p}: {e:?}"));
            assert!(compiles(&s).is_err(), "compiled {p}");
        }
    }

    use super::*;
    use serde_json::json;

    #[test]
    fn without_plugins_drops_named_plugins_everywhere() {
        let mut s = Snapshot::from_json(
            &json!({
                "routes": [{"id": "r", "uri": "/x", "plugins": {"proxy-mirror": {}, "cors": {}}}],
                "services": [{"id": "s", "plugins": {"proxy-mirror": {}, "key-auth": {}}}],
                "consumers": [{"username": "ann", "plugins": {"proxy-mirror": {}, "key-auth": {"key": "k"}}}],
                "plugin_configs": [{"id": 1, "plugins": {"proxy-mirror": {}}}],
                "global_rules": [{"id": "g", "plugins": {"proxy-mirror": {"host": "http://gw:9080"}, "request-id": {}}}],
                "consumer_groups": [{"id": "gold", "plugins": {"proxy-mirror": {}, "limit-count": {"count": 1, "time_window": 1}}}],
                "platform_flows": [{"id": "f", "plugins": {"proxy-mirror": {}, "cors": {}}}]
            })
            .to_string(),
        )
        .unwrap();
        s.remove_plugins(&["proxy-mirror".to_string()]);
        assert_eq!(s.routes[0].plugins.keys().collect::<Vec<_>>(), ["cors"]);
        assert_eq!(
            s.services[0].plugins.keys().collect::<Vec<_>>(),
            ["key-auth"]
        );
        assert_eq!(
            s.consumers[0].plugins.keys().collect::<Vec<_>>(),
            ["key-auth"]
        );
        assert!(s.plugin_configs[0].plugins.is_empty());
        assert_eq!(
            s.global_rules[0].plugins.keys().collect::<Vec<_>>(),
            ["request-id"]
        );
        assert_eq!(
            s.consumer_groups[0].plugins.keys().collect::<Vec<_>>(),
            ["limit-count"]
        );
        assert_eq!(
            s.platform_flows[0].plugins.keys().collect::<Vec<_>>(),
            ["cors"]
        );
    }

    #[test]
    fn parses_plugin_configs_global_rules_and_consumer_groups() {
        let s = Snapshot::from_json(
            &json!({
                "routes": [{"id": "r", "uri": "/x", "plugin_config_id": 3}],
                "plugin_configs": [{"id": 3, "plugins": {"cors": {}}}],
                "global_rules": [{"id": "g", "plugins": {"ip-restriction": {"blacklist": ["1.2.3.4"]}}}],
                "consumer_groups": [{"id": "gold", "plugins": {"limit-count": {"count": 9, "time_window": 60}}}],
                "consumers": [{"username": "ann", "group_id": "gold",
                               "labels": {"custom_id": "c-1"}, "plugins": {}}]
            })
            .to_string(),
        )
        .unwrap();
        assert_eq!(s.routes[0].plugin_config_id.as_deref(), Some("3"));
        assert_eq!(s.plugin_configs[0].id, "3");
        assert!(s.plugin_configs[0].plugins.contains_key("cors"));
        assert_eq!(s.global_rules[0].id, "g");
        assert_eq!(s.consumer_groups[0].id, "gold");
        let ann = &s.consumers[0];
        assert_eq!(ann.group_id.as_deref(), Some("gold"));
        assert_eq!(ann.custom_id(), Some("c-1"));
    }

    #[test]
    fn parses_route_with_inline_upstream_node_map() {
        let s = Snapshot::from_json(
            &json!({"routes": [{
                "id": 1, "uri": "/get", "methods": ["GET"],
                "upstream": {"type": "roundrobin", "nodes": {"127.0.0.1:1980": 2, "10.0.0.2:80": 1}}
            }]})
            .to_string(),
        )
        .unwrap();
        let r = &s.routes[0];
        assert_eq!(r.id, "1");
        assert!(r.enabled());
        let up = r.upstream.as_ref().unwrap();
        assert_eq!(
            up.nodes,
            vec![
                Node {
                    host: "10.0.0.2".into(),
                    port: 80,
                    weight: 1
                },
                Node {
                    host: "127.0.0.1".into(),
                    port: 1980,
                    weight: 2
                },
            ]
        );
    }

    #[test]
    fn parses_node_list_and_references() {
        let s = Snapshot::from_json(
            &json!({
                "routes": [{"id": "r1", "uris": ["/a", "/b*"], "hosts": ["api.example.com"],
                            "service_id": "s1", "status": 0}],
                "services": [{"id": "s1", "upstream_id": 7, "plugins": {"key-auth": {}}}],
                "upstreams": [{"id": 7, "scheme": "https", "pass_host": "node",
                               "nodes": [{"host": "svc", "port": 443, "weight": 5}],
                               "timeout": {"connect": 1, "send": 2, "read": 3}}]
            })
            .to_string(),
        )
        .unwrap();
        assert!(!s.routes[0].enabled());
        assert_eq!(s.routes[0].all_uris(), vec!["/a", "/b*"]);
        assert_eq!(s.routes[0].service_id.as_deref(), Some("s1"));
        assert_eq!(s.services[0].upstream_id.as_deref(), Some("7"));
        let up = &s.upstreams[0];
        assert_eq!(up.id.as_deref(), Some("7"));
        assert_eq!(up.nodes[0].weight, 5);
        assert_eq!(up.timeout.unwrap().read, 3.0);
    }

    #[test]
    fn parses_admin_api_list_response() {
        let body = json!({"total": 1, "list": [{
            "key": "/apisix/consumers/u1", "createdIndex": 5,
            "value": {"username": "u1", "plugins": {"key-auth": {"key": "k1"}}}
        }]});
        let consumers: Vec<Consumer> = parse_admin_list(&body).unwrap();
        assert_eq!(consumers[0].username, "u1");
        let empty: Vec<Route> = parse_admin_list(&json!({"total": 0, "list": {}})).unwrap();
        assert!(empty.is_empty());
    }

    #[test]
    fn rejects_node_without_port() {
        let err = Snapshot::from_json(
            &json!({"upstreams": [{"id": 1, "nodes": {"nohost": 1}}]}).to_string(),
        )
        .unwrap_err();
        assert!(err.contains("without port"), "{err}");
    }
}
