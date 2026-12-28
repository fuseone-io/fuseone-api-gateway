// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The JSON Schemas of the plugins' configurations, derived from the types
//! each configuration is parsed into, so they say what this gateway reads.
//! The artifact (`schemas/plugins.json`) is what the console's forms and
//! JSON editor are given: the backend embeds a copy.

use schemars::JsonSchema;
use serde_json::{json, Value};
use std::collections::BTreeMap;

/// The artifact's format: raised when its shape changes.
pub const FORMAT: u32 = 1;

/// The schema of a configuration parsed into `T`: draft 7, nested types
/// inline (the console's forms read no `$ref`), an absent optional field
/// not spelled as a null.
pub fn of<T: JsonSchema>() -> Value {
    let mut settings = schemars::generate::SchemaSettings::draft07();
    settings.inline_subschemas = true;
    settings.meta_schema = None;
    let mut v = serde_json::to_value(settings.into_generator().into_root_schema_for::<T>())
        .expect("a schema is JSON");
    // the type's name and doc comment (a flattened part's, at times) do not
    // describe the plugin
    if let Some(o) = v.as_object_mut() {
        o.remove("title");
        o.remove("description");
    }
    without_null(&mut v);
    v
}

/// Takes the null-valued keys out of a value's objects, at any depth.
fn without_null_values(v: &mut Value) {
    match v {
        Value::Object(o) => {
            o.retain(|_, v| !v.is_null());
            o.values_mut().for_each(without_null_values);
        }
        Value::Array(a) => a.iter_mut().for_each(without_null_values),
        _ => {}
    }
}

/// Takes the null out of optional fields (`"type": ["string", "null"]`,
/// `anyOf: [..., {"type": "null"}]`): an absent field is how a
/// configuration leaves one out, and APISIX's schemas say so.
fn without_null(v: &mut Value) {
    match v {
        Value::Object(o) => {
            if let Some(Value::Array(types)) = o.get_mut("type") {
                types.retain(|t| t != "null");
                if types.len() == 1 {
                    let t = types.remove(0);
                    o.insert("type".into(), t);
                }
            }
            for key in ["anyOf", "oneOf"] {
                let Some(Value::Array(alts)) = o.get_mut(key) else {
                    continue;
                };
                alts.retain(|a| {
                    a.get("type").is_none_or(|t| t != "null")
                        || a.as_object().is_some_and(|a| a.len() > 1)
                });
                if alts.len() == 1 {
                    let only = alts.remove(0);
                    o.remove(key);
                    if let Value::Object(only) = only {
                        for (k, val) in only {
                            o.entry(k).or_insert(val);
                        }
                    }
                }
            }
            if o.get("default").is_some_and(Value::is_null) {
                o.remove("default");
            }
            // a default object's absent options print as nulls: left out,
            // as a configuration leaves them out
            if let Some(d) = o.get_mut("default") {
                without_null_values(d);
            }
            o.values_mut().for_each(without_null);
        }
        Value::Array(a) => a.iter_mut().for_each(without_null),
        _ => {}
    }
}

// What a field held in a `Value` takes when it is an integer or a
// template (`$http_x_limit`): `#[schemars(with = "IntegerOrString")]`. Not
// a doc comment: it would become every such field's description.
#[derive(JsonSchema)]
#[schemars(untagged)]
#[allow(dead_code)]
pub(crate) enum IntegerOrString {
    Integer(i64),
    String(String),
}

/// Object schemas joined: their properties and required fields, the first
/// part's taking precedence (a logger's own fields, then the common ones).
pub(crate) fn merged(parts: impl IntoIterator<Item = Value>) -> Value {
    let mut properties = serde_json::Map::new();
    let mut required: Vec<Value> = Vec::new();
    for part in parts {
        if let Some(Value::Object(p)) = part.get("properties") {
            for (k, v) in p {
                properties.entry(k.clone()).or_insert_with(|| v.clone());
            }
        }
        for r in part
            .get("required")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
        {
            if !required.contains(r) {
                required.push(r.clone());
            }
        }
    }
    let mut s = json!({"type": "object", "properties": properties});
    if !required.is_empty() {
        s["required"] = Value::Array(required);
    }
    s
}

/// The schema of a plugin that takes any configuration and reads none
/// (prometheus, zipkin: the gateway has its own metrics and tracing).
pub fn any() -> Value {
    json!({"type": "object"})
}

/// What makes a plugin's schema.
type Schema = fn() -> Value;

/// Every plugin's schema, by name.
pub fn all() -> BTreeMap<&'static str, Value> {
    use super::*;
    let schemas: &[(&str, Schema)] = &[
        (
            "ai-aliyun-content-moderation",
            ai::moderation::AliyunModeration::schema,
        ),
        (
            "ai-aws-content-moderation",
            ai::moderation::AwsModeration::schema,
        ),
        ("ai-cache", ai::cache::schema),
        ("ai-lakera-guard", ai::lakera::schema),
        ("ai-prompt-decorator", ai::prompt::PromptDecorator::schema),
        ("ai-prompt-guard", ai::prompt::PromptGuard::schema),
        ("ai-prompt-template", ai::prompt::PromptTemplate::schema),
        ("ai-proxy", ai::proxy::schema),
        ("ai-proxy-multi", ai::proxy::multi_schema),
        ("ai-rag", ai::rag::schema),
        ("ai-rate-limiting", ai::rate_limiting::schema),
        ("ai-request-rewrite", ai::rewrite::schema),
        ("api-breaker", traffic::api_breaker::schema),
        ("api-composition", integration::api_composition::schema),
        ("authz-keycloak", auth::authz_keycloak::schema),
        ("basic-auth", auth::basic_auth::schema),
        (
            "clickhouse-logger",
            observability::clickhouse_logger::schema,
        ),
        ("client-cert", auth::client_cert::schema),
        ("client-control", traffic::client_control::schema),
        ("client-ip-allowlist", security::client_ip_allowlist::schema),
        (
            "consumer-restriction",
            security::consumer_restriction::schema,
        ),
        ("cors", cors::schema),
        ("csrf", security::csrf::schema),
        ("data-masking", transform::data_masking::schema),
        ("degraphql", transform::degraphql::schema),
        (
            "elasticsearch-logger",
            observability::elasticsearch_logger::schema,
        ),
        ("fault-injection", transform::fault_injection::schema),
        ("file-logger", observability::file_logger::schema),
        ("forward-auth", auth::forward_auth::schema),
        ("fuseone-timing", observability::fuseone_timing::schema),
        ("geoip-restriction", security::geoip_restriction::schema),
        ("graphql-allowlist", graphql::allowlist::schema),
        ("graphql-complexity", graphql::complexity::schema),
        ("graphql-depth-limit", graphql::depth_limit::schema),
        (
            "graphql-introspection-guard",
            graphql::introspection_guard::schema,
        ),
        ("graphql-proxy-cache", cache::graphql_proxy_cache::schema),
        ("grpc-transcode", transform::grpc_transcode::schema),
        ("grpc-web", transform::grpc_web::schema),
        ("gzip", transform::gzip::schema),
        ("hmac-auth", auth::hmac_auth::schema),
        ("hmac-signature", auth::hmac_signature::schema),
        ("http-callout", integration::http_callout::schema),
        ("http-logger", observability::http_logger::schema),
        (
            "ip-restriction",
            security::restrictions::IpRestriction::schema,
        ),
        ("jwt-auth", auth::jwt_auth::schema),
        ("kafka-logger", observability::kafka_logger::schema),
        ("key-auth", auth::key_auth::schema),
        ("ldap-auth", auth::ldap_auth::schema),
        ("limit-conn", traffic::limit_conn::schema),
        ("limit-count", traffic::limit_count::schema),
        ("limit-req", traffic::limit_req::schema),
        ("mocking", transform::mocking::schema),
        ("oidc-jwt", auth::oidc_jwt::schema),
        ("opa", auth::opa::schema),
        ("openid-connect", auth::openid_connect::schema),
        ("opentelemetry", observability::opentelemetry::schema),
        ("prometheus", any),
        ("proxy-cache", cache::proxy_cache::schema),
        ("proxy-mirror", traffic::proxy_mirror::schema),
        ("proxy-rewrite", transform::proxy_rewrite::schema),
        ("public-api", integration::public_api::schema),
        ("real-ip", transform::real_ip::schema),
        ("redirect", transform::redirect::schema),
        (
            "referer-restriction",
            security::restrictions::RefererRestriction::schema,
        ),
        ("request-id", transform::request_id::schema),
        ("request-validation", security::request_validation::schema),
        ("response-rewrite", transform::response_rewrite::schema),
        ("rest-to-soap", transform::rest_to_soap::schema),
        ("rocketmq-logger", observability::rocketmq_logger::schema),
        ("script", transform::script::schema),
        (
            "skywalking-logger",
            observability::skywalking_logger::schema,
        ),
        ("sls-logger", observability::sls_logger::schema),
        ("syslog", observability::syslog::schema),
        ("tcp-logger", observability::tcp_logger::schema),
        ("threat-protection", security::threat_protection::schema),
        ("traffic-split", traffic::traffic_split::schema),
        (
            "ua-restriction",
            security::restrictions::UaRestriction::schema,
        ),
        ("udp-logger", observability::udp_logger::schema),
        ("uri-blocker", security::restrictions::UriBlocker::schema),
        ("xml-json", transform::xml_json::schema),
        ("zipkin", any),
    ];
    schemas.iter().map(|(n, f)| (*n, with_meta(f()))).collect()
}

/// A schema that refuses unknown fields still takes the `_meta` every
/// plugin accepts (disable, filter, priority...), which the engine reads.
fn with_meta(mut schema: Value) -> Value {
    if schema["additionalProperties"] == Value::Bool(false) {
        if let Some(props) = schema["properties"].as_object_mut() {
            props
                .entry("_meta")
                .or_insert_with(|| json!({"type": "object"}));
        }
    }
    schema
}

/// The artifact: the format and every plugin's schema.
pub fn artifact() -> Value {
    json!({"format": FORMAT, "plugins": all()})
}

/// The artifact as written to `schemas/plugins.json`.
pub fn artifact_text() -> String {
    let mut s = serde_json::to_string_pretty(&artifact()).expect("JSON");
    s.push('\n');
    s
}

#[cfg(test)]
mod tests {
    use super::*;

    /// The plugins `build` makes, read from its match arms.
    fn built() -> Vec<String> {
        let src = include_str!("mod.rs");
        let start = src.find("pub fn build(").expect("build()");
        let body = &src[start..];
        let body = &body[..body.find("\n}\n").unwrap_or(body.len())];
        let arm =
            regex::Regex::new(r#"(?m)^\s+((?:"[a-z0-9-]+"\s*\|\s*)*"[a-z0-9-]+")\s*=>"#).unwrap();
        let name = regex::Regex::new(r#""([a-z0-9-]+)""#).unwrap();
        let mut names: Vec<String> = arm
            .captures_iter(body)
            .flat_map(|c| {
                name.captures_iter(&c[1])
                    .map(|n| n[1].to_string())
                    .collect::<Vec<_>>()
            })
            .filter(|n| !n.starts_with("test-recorder"))
            .chain(
                super::super::OBSERVABILITY_ONLY
                    .iter()
                    .map(|n| n.to_string()),
            )
            .collect();
        names.sort();
        names.dedup();
        names
    }

    #[test]
    fn every_plugin_the_gateway_builds_has_a_schema() {
        let have: Vec<String> = all().keys().map(|k| k.to_string()).collect();
        let missing: Vec<_> = built().into_iter().filter(|n| !have.contains(n)).collect();
        assert!(missing.is_empty(), "no schema: {missing:?}");
        let extra: Vec<_> = have.iter().filter(|n| !built().contains(n)).collect();
        assert!(extra.is_empty(), "not built: {extra:?}");
    }

    #[test]
    fn schemas_are_objects_with_their_nested_types_inline() {
        for (name, s) in all() {
            assert_eq!(s["type"], "object", "{name}: {s}");
            let text = s.to_string();
            assert!(!text.contains("$ref"), "{name}: {text}");
            assert!(!text.contains("\"null\""), "{name}: {text}");
        }
    }

    /// Every `default` (at any depth), with the schema it is the default of.
    fn defaults<'a>(path: &str, s: &'a Value, out: &mut Vec<(String, &'a Value, &'a Value)>) {
        let Some(o) = s.as_object() else { return };
        if let Some(d) = o.get("default") {
            out.push((path.to_string(), s, d));
        }
        for (k, v) in o {
            match (k.as_str(), v) {
                ("properties", Value::Object(props)) => {
                    for (name, p) in props {
                        defaults(&format!("{path}.{name}"), p, out);
                    }
                }
                ("default", _) => {}
                (_, Value::Object(_)) => defaults(&format!("{path}/{k}"), v, out),
                (_, Value::Array(a)) => {
                    for (i, item) in a.iter().enumerate() {
                        defaults(&format!("{path}/{k}[{i}]"), item, out);
                    }
                }
                _ => {}
            }
        }
    }

    #[test]
    fn every_default_is_valid_by_its_schema() {
        let all = all();
        let mut checked = 0;
        for (name, s) in &all {
            let mut found = Vec::new();
            defaults(name, s, &mut found);
            for (path, schema, default) in found {
                let mut schema = schema.clone();
                schema.as_object_mut().unwrap().remove("default");
                let v = crate::jsonschema::Validator::compile(&schema)
                    .unwrap_or_else(|e| panic!("{path}: {e}"));
                let mut d = default.clone();
                if let Err(e) = v.validate(&mut d) {
                    panic!("{path}: default {default} is not valid: {e}");
                }
                checked += 1;
            }
        }
        assert!(checked > 100, "{checked} defaults");
    }

    #[test]
    fn graphql_allowlist_offers_no_hash_algorithm() {
        // the hash is always MD5
        assert!(all()["graphql-allowlist"]["properties"]
            .get("hash_algorithm")
            .is_none());
    }

    #[test]
    fn cors_reads_its_fields_with_their_defaults() {
        let s = &all()["cors"];
        assert_eq!(s["properties"]["allow_origins"]["type"], "string");
        assert_eq!(s["properties"]["allow_origins"]["default"], "*");
        assert_eq!(s["properties"]["max_age"]["default"], 5);
        assert_eq!(s["properties"]["allow_origins_by_regex"]["type"], "array");
        // rejected by the gateway: not offered
        assert!(
            s["properties"].get("allow_origins_by_metadata").is_none(),
            "{s}"
        );
    }

    /// `schemas/plugins.json` is what the schemas are; with
    /// UPDATE_PLUGIN_SCHEMAS=1 the test writes it.
    #[test]
    fn the_artifact_is_current() {
        let path = concat!(env!("CARGO_MANIFEST_DIR"), "/schemas/plugins.json");
        let want = artifact_text();
        if std::env::var_os("UPDATE_PLUGIN_SCHEMAS").is_some() {
            std::fs::write(path, &want).unwrap();
        }
        let have = std::fs::read_to_string(path).unwrap_or_default();
        assert!(
            have == want,
            "schemas/plugins.json is stale: run the gateway's tests with UPDATE_PLUGIN_SCHEMAS=1"
        );
    }
}
