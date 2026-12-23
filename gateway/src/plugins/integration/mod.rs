// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! FuseOne's plugins that call other services while serving a request
//! (wave 2), ported from `custom-plugins/`.

pub mod api_composition;
pub mod http_callout;
pub mod public_api;

use crate::plugins::{PluginCtx, RequestInfo};
use regex::Regex;
use serde_json::Value;
use std::sync::LazyLock;

static VAR: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"(?-u)\$(\w+)").unwrap());

/// `$name` replaced by the nginx variable (empty when unset), as the Lua
/// plugins' `ngx.re.gsub(s, [[\$(\w+)]], ngx.var[...])` does.
pub(crate) fn substitute(s: &str, req: &RequestInfo, ctx: &PluginCtx) -> String {
    if !s.contains('$') {
        return s.to_string();
    }
    VAR.replace_all(s, |c: &regex::Captures| {
        crate::vars::get(&c[1], req, ctx)
            .map(|v| v.into_owned())
            .unwrap_or_default()
    })
    .into_owned()
}

/// Lua's `tostring` of a value decoded by cjson.
pub(crate) fn lua_tostring(v: &Value) -> String {
    match v {
        Value::String(s) => s.clone(),
        Value::Number(n) => crate::lua::lua_number(n.as_f64().unwrap_or_default()),
        Value::Bool(b) => b.to_string(),
        Value::Null => "userdata: NULL".into(),
        // a table's address: there is nothing stable to send
        _ => "table".into(),
    }
}

/// The simple JSONPath of the Lua plugins: `$.a.b`, where `a[*]` takes the
/// first element of the array `a` holds.
pub(crate) fn jsonpath<'a>(data: &'a Value, path: &str) -> Option<&'a Value> {
    let cleaned = path
        .strip_prefix("$.")
        .or_else(|| path.strip_prefix('$'))
        .unwrap_or(path);
    let mut current = data;
    for seg in cleaned.split('.').filter(|s| !s.is_empty()) {
        match seg.strip_suffix("[*]").filter(|f| !f.is_empty()) {
            Some(field) => {
                let list = current.as_object()?.get(field)?.as_array()?;
                current = list.first()?;
            }
            None => current = current.as_object()?.get(seg)?,
        }
    }
    Some(current)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    #[test]
    fn variables_and_paths() {
        let req = Req::get("/a?id=7").header("x-t", "acme");
        let ctx = PluginCtx::default();
        assert_eq!(
            substitute("u=$uri&id=$arg_id&t=$http_x_t&n=$nope$", &req.info(), &ctx),
            "u=/a&id=7&t=acme&n=$"
        );
        let doc = json!({"user": {"id": "u1"}, "items": [{"id": 7}], "empty": [], "s": "x",
            "nil": null});
        assert_eq!(jsonpath(&doc, "$.user.id"), Some(&json!("u1")));
        assert_eq!(jsonpath(&doc, "items[*].id"), Some(&json!(7)));
        assert_eq!(jsonpath(&doc, "$.empty[*]"), None);
        assert_eq!(jsonpath(&doc, "$.s[*]"), None);
        assert_eq!(jsonpath(&doc, "$.s.x"), None);
        assert_eq!(jsonpath(&doc, "$"), Some(&doc));
        assert_eq!(
            jsonpath(&doc, "$.nil").map(lua_tostring).as_deref(),
            Some("userdata: NULL")
        );
        assert_eq!(lua_tostring(&json!(0.5)), "0.5");
        assert_eq!(lua_tostring(&json!(false)), "false");
    }
}
