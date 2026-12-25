// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Named lists: a plugin setting's array can hold `"$list://<id>"`, which
//! stands for the values of that list, so a set of addresses (or countries,
//! or strings) lives in one place and every policy using it follows its
//! edits:
//!
//! ```json
//! {"ip-restriction": {"whitelist": ["$list://offices", "10.9.0.1"]}}
//! ```
//!
//! References are expanded while building each plugin, in every plugin
//! setting (routes, services, consumers, consumer groups, plugin configs,
//! global rules, platform flows, stream routes). A reference that cannot be
//! expanded (no such list, or a list with an invalid item) is left as it is,
//! and the plugin holding it is refused ([`unresolved`]): its route answers
//! 503, never as if the list were empty. A fuseone-gw resource.

use crate::config::{NamedList, Snapshot};
use crate::ipmatch::IpMatcher;
use serde_json::{Map, Value};
use std::collections::HashMap;

pub const LIST_PREFIX: &str = "$list://";

/// The longest a string entry is, in bytes.
const MAX_STRING: usize = 512;

/// The values of a list, checked against its kind.
fn values(l: &NamedList) -> Result<Vec<Value>, String> {
    let check: fn(&str) -> Result<(), String> = match l.kind.as_str() {
        "ip" => |v| {
            // the prefix length as the console writes it: "8", not "08" or "+8"
            if let Some((_, len)) = v.split_once('/') {
                if !len.bytes().all(|b| b.is_ascii_digit())
                    || (len.len() > 1 && len.starts_with('0'))
                {
                    return Err(format!("{v:?}: bad prefix length"));
                }
            }
            IpMatcher::new(&[v]).map(|_| ())
        },
        "country" => |v| {
            (v.len() == 2 && v.bytes().all(|b| b.is_ascii_uppercase()))
                .then_some(())
                .ok_or_else(|| format!("{v:?} is not an ISO 3166 country code"))
        },
        "string" => |v| {
            (!v.is_empty() && v.len() <= MAX_STRING)
                .then_some(())
                .ok_or_else(|| format!("a value must be 1 to {MAX_STRING} bytes"))
        },
        other => return Err(format!("unknown kind {other:?}")),
    };
    l.items
        .iter()
        .map(|i| check(i.value.trim()).map(|_| Value::String(i.value.trim().to_string())))
        .collect()
}

fn expand_value(v: &mut Value, lists: &HashMap<&str, Vec<Value>>) {
    match v {
        Value::Array(items) => {
            let mut out = Vec::with_capacity(items.len());
            for mut item in std::mem::take(items) {
                let found = item
                    .as_str()
                    .and_then(|s| s.strip_prefix(LIST_PREFIX))
                    .and_then(|id| lists.get(id));
                match found {
                    Some(values) => out.extend(values.iter().cloned()),
                    None => {
                        expand_value(&mut item, lists);
                        out.push(item);
                    }
                }
            }
            *items = out;
        }
        Value::Object(m) => m.values_mut().for_each(|v| expand_value(v, lists)),
        _ => {}
    }
}

fn plugin_maps(s: &mut Snapshot) -> impl Iterator<Item = &mut Map<String, Value>> {
    s.routes
        .iter_mut()
        .map(|r| &mut r.plugins)
        .chain(s.services.iter_mut().map(|x| &mut x.plugins))
        .chain(s.consumers.iter_mut().map(|c| &mut c.plugins))
        .chain(s.platform_flows.iter_mut().map(|f| &mut f.plugins))
        .chain(s.stream_routes.iter_mut().map(|r| &mut r.plugins))
        .chain(
            s.plugin_configs
                .iter_mut()
                .chain(&mut s.global_rules)
                .chain(&mut s.consumer_groups)
                .map(|p| &mut p.plugins),
        )
}

/// Expands the list references of `s` in place; the problems of its lists
/// (whose references are then refused), one per list.
pub fn expand(s: &mut Snapshot) -> Vec<String> {
    expand_matching(s, |_| true)
}

fn expand_matching(s: &mut Snapshot, include: impl Fn(&NamedList) -> bool) -> Vec<String> {
    let mut problems = Vec::new();
    let lists = std::mem::take(&mut s.lists);
    let mut by_id: HashMap<&str, Vec<Value>> = HashMap::new();
    for l in lists.iter().filter(|l| include(l)) {
        match values(l) {
            Ok(v) => {
                by_id.insert(&l.id, v);
            }
            Err(e) => problems.push(format!("list {}: {e}", l.id)),
        }
    }
    if !by_id.is_empty() {
        for map in plugin_maps(s) {
            map.values_mut().for_each(|v| expand_value(v, &by_id));
        }
    }
    s.lists = lists;
    problems
}

// Only lists that supply secret references need to reach the resolver.
// Leave nested list references for one pass at compile time, so they
// remain unresolved and the plugin is refused as before.
fn needs_early_expansion(l: &NamedList) -> bool {
    l.kind == "string"
        && l.items
            .iter()
            .any(|i| crate::secrets::contains_reference(i.value.trim()))
        && !l
            .items
            .iter()
            .any(|i| i.value.trim().starts_with(LIST_PREFIX))
}

pub(crate) fn before_secrets(s: &mut Snapshot) -> Vec<String> {
    expand_matching(s, needs_early_expansion)
}

/// One checked copy per list for the lifetime of the compilation. Expanded
/// settings are local to the resource being built, never the served snapshot.
#[derive(Default)]
pub(crate) struct Catalog<'a>(HashMap<&'a str, Vec<Value>>);

impl<'a> Catalog<'a> {
    pub(crate) fn new(s: &'a Snapshot, warnings: &mut Vec<String>) -> Self {
        let mut by_id = HashMap::new();
        for l in s.lists.iter().filter(|l| !needs_early_expansion(l)) {
            match values(l) {
                Ok(v) => {
                    by_id.insert(l.id.as_str(), v);
                }
                Err(e) => warnings.push(format!("list {}: {e}", l.id)),
            }
        }
        Self(by_id)
    }
    pub(crate) fn apply(&self, set: &mut Map<String, Value>) {
        if !self.0.is_empty() {
            for v in set.values_mut() {
                if unresolved(v).is_some() {
                    expand_value(v, &self.0);
                }
            }
        }
    }
    pub(crate) fn with_expanded<'b>(
        &self,
        set: &'b Map<String, Value>,
    ) -> std::borrow::Cow<'b, Map<String, Value>> {
        if self.0.is_empty() || !set.values().any(|v| unresolved(v).is_some()) {
            return std::borrow::Cow::Borrowed(set);
        }
        let mut copy = set.clone();
        self.apply(&mut copy);
        std::borrow::Cow::Owned(copy)
    }
}

/// The first list reference left in a plugin's settings: one that could
/// not be expanded.
pub fn unresolved(conf: &Value) -> Option<&str> {
    match conf {
        Value::Array(l) => l.iter().find_map(|v| match v {
            Value::String(s) => s.strip_prefix(LIST_PREFIX),
            _ => unresolved(v),
        }),
        Value::Object(m) => m.values().find_map(unresolved),
        _ => None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn snapshot(v: Value) -> Snapshot {
        Snapshot::from_json(&v.to_string()).unwrap()
    }

    #[test]
    fn references_become_the_lists_values_where_they_stand() {
        let mut s = snapshot(json!({
            "lists": [
                {"id": "offices", "kind": "ip", "items": [
                    {"value": "10.1.0.0/16", "comment": "Recife"}, {"value": " 192.0.2.7 "}]},
                {"id": "bots", "kind": "string", "items": [{"value": "BadBot"}]},
                {"id": "latam", "kind": "country", "items": [{"value": "BR"}, {"value": "AR"}]}
            ],
            "routes": [{"id": "r", "uri": "/", "plugins": {
                "ip-restriction": {"whitelist": ["127.0.0.1", "$list://offices"]},
                "ua-restriction": {"denylist": ["$list://bots", "curl"]},
                "geoip-restriction": {"allow": [{"country": "PT"}]},
                "nested": {"a": {"b": [["$list://latam"]]}}
            }}],
            "platform_flows": [{"id": "f", "plugins": {"ip-restriction": {"blacklist": ["$list://offices"]}}}],
            "consumer_groups": [{"id": "g", "plugins": {"x": {"l": ["$list://bots"]}}}]
        }));
        assert!(expand(&mut s).is_empty());
        let p = &s.routes[0].plugins;
        assert_eq!(
            p["ip-restriction"]["whitelist"],
            json!(["127.0.0.1", "10.1.0.0/16", "192.0.2.7"])
        );
        assert_eq!(p["ua-restriction"]["denylist"], json!(["BadBot", "curl"]));
        assert_eq!(p["nested"]["a"]["b"], json!([["BR", "AR"]]));
        assert_eq!(
            s.platform_flows[0].plugins["ip-restriction"]["blacklist"],
            json!(["10.1.0.0/16", "192.0.2.7"])
        );
        assert_eq!(s.consumer_groups[0].plugins["x"]["l"], json!(["BadBot"]));
        assert!(unresolved(&p["ip-restriction"]).is_none());
        assert_eq!(s.lists.len(), 3, "the lists stay in the snapshot");
    }

    #[test]
    fn a_reference_that_cannot_be_expanded_is_left_for_its_plugin_to_be_refused() {
        let mut s = snapshot(json!({
            "lists": [
                {"id": "bad", "kind": "ip", "items": [{"value": "10.0.0.1"}, {"value": "not-an-ip"}]},
                {"id": "weird", "kind": "colour", "items": []},
                {"id": "lower", "kind": "country", "items": [{"value": "br"}]}
            ],
            "routes": [{"id": "r", "uri": "/", "plugins": {
                "ip-restriction": {"whitelist": ["$list://bad"]},
                "other": {"l": ["$list://missing"]}
            }}]
        }));
        let problems = expand(&mut s);
        assert_eq!(problems.len(), 3, "{problems:?}");
        assert!(problems[0].contains("not-an-ip"));
        let p = &s.routes[0].plugins;
        assert_eq!(unresolved(&p["ip-restriction"]), Some("bad"));
        assert_eq!(unresolved(&p["other"]), Some("missing"));
    }

    #[test]
    fn a_plugin_with_an_unusable_list_is_refused() {
        let s = snapshot(json!({
            "routes": [{"id": "r", "uri": "/", "plugins": {
                "ip-restriction": {"blacklist": ["$list://missing"]}}}]
        }));
        let c = crate::engine::compile(&s, 1);
        assert!(
            c.warnings
                .iter()
                .any(|w| w.contains("no usable list missing")),
            "{:?}",
            c.warnings
        );
    }

    #[test]
    fn a_scalar_is_text_and_an_array_item_a_reference() {
        let mut s = snapshot(json!({
            "routes": [{"id":"r","uri":"/","plugins":{"ip-restriction":{
                "message":"$list://offices", "blacklist":["192.0.2.1"]
            }}}]
        }));
        assert!(expand(&mut s).is_empty());
        let compiled = crate::engine::compile(&s, 1);
        assert!(
            !compiled
                .warnings
                .iter()
                .any(|w| w.contains("no usable list")),
            "{:?}",
            compiled.warnings
        );
        assert_eq!(
            unresolved(&json!({"nested":[["$list://offices"]]})),
            Some("offices")
        );
    }

    #[tokio::test]
    async fn plain_lists_stay_compact_until_compilation() {
        let input = snapshot(json!({
            "lists":[{"id":"office","kind":"ip","items":[{"value":"192.0.2.1"}]}],
            "routes":[{"id":"r","uri":"/","plugins":{"ip-restriction":{"whitelist":["$list://office"]}}}],
            "platform_flows":[{"id":"global-t","plugins":{"ip-restriction":{"blacklist":["$list://office"]}}}],
            "consumer_groups":[{"id":"team","plugins":{"ip-restriction":{"whitelist":["$list://office"]}}}],
            "consumers":[{"username":"u","group_id":"team","plugins":{}}],
            "global_rules":[{"id":"g","plugins":{"ip-restriction":{"whitelist":["$list://office"]}}}]
        }));
        let compose = crate::provider::Compose {
            cert_dir: None,
            skip_plugins: vec![],
            secrets: Default::default(),
        };
        let serving = compose.apply(input.clone()).await.unwrap();
        assert_eq!(serving.routes[0].plugins, input.routes[0].plugins);
        let c = crate::engine::compile(&serving, 1);
        assert!(
            !c.warnings
                .iter()
                .any(|w| w.contains("list office") || w.contains("invalid ip")),
            "{:?}",
            c.warnings
        );
        assert_eq!(c.routes[0].plugins.len(), 1);
        assert_eq!(c.global.len(), 1);
        assert_eq!(c.consumers.by_name["u"].plugins.len(), 1);
    }

    #[test]
    fn a_regex_does_not_expand_unrelated_lists_during_composition() {
        let mut s = snapshot(json!({
            "lists":[
                {"id":"office","kind":"ip","items":[{"value":"192.0.2.1"}]},
                {"id":"bots","kind":"string","items":[{"value":"Bot$"}]}
            ],
            "routes":[{"id":"r","uri":"/","plugins":{"ip-restriction":{"whitelist":["$list://office"]}}}]
        }));
        assert!(before_secrets(&mut s).is_empty());
        assert_eq!(
            s.routes[0].plugins["ip-restriction"]["whitelist"],
            json!(["$list://office"])
        );
        let mut plugins = s.routes[0].plugins.clone();
        Catalog::new(&s, &mut vec![]).apply(&mut plugins);
        assert_eq!(plugins["ip-restriction"]["whitelist"], json!(["192.0.2.1"]));
    }

    #[test]
    fn only_lists_with_secret_references_expand_before_resolution() {
        let mut s = snapshot(json!({
            "lists":[
                {"id":"static","kind":"string","items":[{"value":"Bot$"}]},
                {"id":"env","kind":"string","items":[{"value":"$ENV://FOGW_TEST_VAR"}]},
                {"id":"token","kind":"string","items":[{"value":"Bearer $secret://vault/1/app/key"}]},
                {"id":"nested","kind":"string","items":[{"value":"$list://static"},{"value":"$env://FOGW_TEST_VAR"}]}
            ],
            "routes":[{"id":"r","uri":"/","plugins":{"example":{
                "items":["$list://env","$list://static","$list://token"],
                "invalid":["$list://nested"]
            }}}]
        }));
        assert!(before_secrets(&mut s).is_empty());
        let mut plugins = s.routes[0].plugins.clone();
        assert_eq!(
            plugins["example"]["items"],
            json!([
                "$ENV://FOGW_TEST_VAR",
                "$list://static",
                "Bearer $secret://vault/1/app/key"
            ])
        );
        Catalog::new(&s, &mut vec![]).apply(&mut plugins);
        assert_eq!(
            plugins["example"]["items"],
            json!([
                "$ENV://FOGW_TEST_VAR",
                "Bot$",
                "Bearer $secret://vault/1/app/key"
            ])
        );
        assert!(unresolved(&plugins["example"]["invalid"]).is_some());
    }
}
