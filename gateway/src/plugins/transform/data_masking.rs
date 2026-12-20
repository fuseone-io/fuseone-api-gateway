//! `data-masking` (FuseOne's own, wave 2), ported from `custom-plugins/`:
//! masks fields of JSON response bodies, chosen by simple JSONPaths
//! (`$.a.b`, `$.list[*].c`), before they reach the client.
//!
//! Strategies: `full` (the replacement), `partial` (only the last
//! `visible_chars` bytes shown), `hash` (`sha256:<hex>`), `email` (the
//! local part masked after its first character) and `phone` (digits
//! masked but the country code and the last four). Masked values become
//! strings; values are turned to text as Lua's `tostring` does.

use crate::plugins::transform::response_rewrite::decode;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, RequestInfo, ResponseHeader,
};
use serde::Deserialize;
use serde_json::Value;

const NAME: &str = "data-masking";

fn stars() -> String {
    "***".into()
}
fn four() -> i64 {
    4
}

#[derive(Deserialize)]
struct RuleConf {
    path: String,
    strategy: Option<String>,
    #[serde(default = "stars")]
    replacement: String,
    #[serde(default = "four")]
    visible_chars: i64,
}

#[derive(Deserialize)]
struct Conf {
    rules: Vec<RuleConf>,
    content_types: Option<Vec<String>>,
    #[serde(default)]
    enabled_for_debug: bool,
}

#[derive(Debug, Clone, Copy, PartialEq)]
enum Strategy {
    Full,
    Partial,
    Hash,
    Email,
    Phone,
}

/// A path segment: a field, or a field holding an array (`field[*]`).
#[derive(Debug, PartialEq)]
struct Segment {
    field: String,
    wildcard: bool,
}

struct Rule {
    segments: Vec<Segment>,
    strategy: Strategy,
    replacement: String,
    visible: usize,
}

pub struct DataMasking {
    rules: Vec<Rule>,
    content_types: Vec<String>,
    debug_bypass: bool,
}

/// `$.a.b[*].c` as segments (`$.` or `$` dropped, empty parts skipped).
fn parse_path(path: &str) -> Vec<Segment> {
    let cleaned = path
        .strip_prefix("$.")
        .or_else(|| path.strip_prefix('$'))
        .unwrap_or(path);
    cleaned
        .split('.')
        .filter(|s| !s.is_empty())
        .map(|s| match s.strip_suffix("[*]").filter(|f| !f.is_empty()) {
            Some(field) => Segment {
                field: field.to_string(),
                wildcard: true,
            },
            None => Segment {
                field: s.to_string(),
                wildcard: false,
            },
        })
        .collect()
}

impl DataMasking {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.rules.is_empty() {
            return Err(invalid(NAME, "rules must not be empty"));
        }
        let mut rules = Vec::new();
        for r in c.rules {
            let strategy = match r.strategy.as_deref().unwrap_or("full") {
                "full" => Strategy::Full,
                "partial" => Strategy::Partial,
                "hash" => Strategy::Hash,
                "email" => Strategy::Email,
                "phone" => Strategy::Phone,
                other => return Err(invalid(NAME, format!("unknown strategy {other:?}"))),
            };
            if r.visible_chars < 1 {
                return Err(invalid(NAME, "visible_chars must be at least 1"));
            }
            rules.push(Rule {
                segments: parse_path(&r.path),
                strategy,
                replacement: r.replacement,
                visible: r.visible_chars as usize,
            });
        }
        Ok(DataMasking {
            rules,
            content_types: c
                .content_types
                .unwrap_or_else(|| vec!["application/json".into()]),
            debug_bypass: c.enabled_for_debug,
        })
    }

    fn masks(&self, content_type: Option<&str>) -> bool {
        content_type.is_some_and(|ct| self.content_types.iter().any(|t| ct.contains(t.as_str())))
    }
}

/// Lua's `tostring` of a decoded JSON value.
fn lua_tostring(v: &Value) -> String {
    match v {
        Value::String(s) => s.clone(),
        Value::Number(n) => match n.as_i64() {
            Some(i) if i.unsigned_abs() < 1 << 53 => crate::lua::lua_number(i as f64),
            _ => crate::lua::lua_number(n.as_f64().unwrap_or_default()),
        },
        Value::Bool(b) => b.to_string(),
        Value::Null => "userdata: NULL".into(),
        _ => "table".into(),
    }
}

fn mask(v: &Value, rule: &Rule) -> Value {
    let s = lua_tostring(v);
    let b = s.as_bytes();
    let text = |bytes: Vec<u8>| Value::String(String::from_utf8_lossy(&bytes).into_owned());
    match rule.strategy {
        Strategy::Full => Value::String(rule.replacement.clone()),
        Strategy::Partial => {
            if b.len() <= rule.visible {
                return Value::String("*".repeat(b.len()));
            }
            let mut out = vec![b'*'; b.len() - rule.visible];
            out.extend_from_slice(&b[b.len() - rule.visible..]);
            text(out)
        }
        Strategy::Hash => {
            let digest = openssl::sha::sha256(b);
            let hex: String = digest.iter().map(|x| format!("{x:02x}")).collect();
            Value::String(format!("sha256:{hex}"))
        }
        Strategy::Email => match b.iter().position(|c| *c == b'@') {
            None | Some(0) => Value::String(rule.replacement.clone()),
            Some(1) => text([b"*", &b[1..]].concat()),
            Some(at) => {
                let mut out = vec![b[0]];
                out.extend(std::iter::repeat_n(b'*', at - 1));
                out.extend_from_slice(&b[at..]);
                text(out)
            }
        },
        Strategy::Phone => {
            let digits = b.iter().filter(|c| c.is_ascii_digit()).count();
            if digits <= 4 {
                return Value::String("*".repeat(b.len()));
            }
            let keep_start = if b.first() == Some(&b'+') { 3 } else { 2 };
            let mut seen = 0;
            let out = b
                .iter()
                .map(|c| {
                    if !c.is_ascii_digit() {
                        return *c;
                    }
                    seen += 1;
                    if seen <= keep_start || seen > digits - 4 {
                        *c
                    } else {
                        b'*'
                    }
                })
                .collect();
            text(out)
        }
    }
}

/// Masks what `segments` reach in `data` (objects only; a wildcard
/// segment walks the array its field holds).
fn mask_at(data: &mut Value, segments: &[Segment], rule: &Rule) {
    let Some((seg, rest)) = segments.split_first() else {
        return;
    };
    let Some(child) = data.as_object_mut().and_then(|o| o.get_mut(&seg.field)) else {
        return;
    };
    if seg.wildcard {
        let Value::Array(items) = child else { return };
        for item in items {
            if rest.is_empty() {
                *item = mask(item, rule);
            } else if item.is_object() || item.is_array() {
                mask_at(item, rest, rule);
            }
        }
    } else if rest.is_empty() {
        *child = mask(child, rule);
    } else if child.is_object() || child.is_array() {
        mask_at(child, rest, rule);
    }
}

/// The body with control characters inside strings escaped: cjson accepts
/// them raw, serde_json does not.
fn escape_controls(body: &[u8]) -> std::borrow::Cow<'_, [u8]> {
    if !body.iter().any(|b| *b < 0x20) {
        return body.into();
    }
    let mut out = Vec::with_capacity(body.len() + 16);
    let (mut in_string, mut escaped) = (false, false);
    for &b in body {
        if in_string {
            if escaped {
                escaped = false;
            } else if b == b'\\' {
                escaped = true;
            } else if b == b'"' {
                in_string = false;
            } else if b < 0x20 {
                out.extend_from_slice(format!("\\u{b:04x}").as_bytes());
                continue;
            }
        } else if b == b'"' {
            in_string = true;
        }
        out.push(b);
    }
    out.into()
}

impl DataMasking {
    pub(crate) fn mask_body(&self, body: &[u8]) -> Option<Vec<u8>> {
        let mut doc: Value = serde_json::from_slice(&escape_controls(body)).ok()?;
        for rule in self.rules.iter().filter(|r| !r.segments.is_empty()) {
            mask_at(&mut doc, &rule.segments, rule);
        }
        serde_json::to_vec(&doc).ok()
    }
}

impl Plugin for DataMasking {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        110
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        Outcome::Continue
    }
    fn on_response(&self) -> bool {
        true
    }
    fn header_filter(
        &self,
        req: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) -> Option<usize> {
        let ct = resp
            .headers
            .get("content-type")
            .and_then(|v| v.to_str().ok());
        if !self.masks(ct) {
            return None;
        }
        for h in ["content-length", "last-modified", "etag"] {
            resp.remove_header(h);
        }
        if self.debug_bypass && req.headers.contains_key("x-fuseone-debug") {
            return None;
        }
        if let Some(enc) = resp
            .headers
            .get("content-encoding")
            .and_then(|v| v.to_str().ok())
        {
            // decoded to be masked (the Lua plugin drops the header and
            // masks nothing)
            ctx.response_encoding.get_or_insert_with(|| enc.to_string());
            resp.remove_header("content-encoding");
        }
        // the whole body, as the Lua plugin buffers it
        Some(usize::MAX)
    }
    fn body_filter(&self, body: &mut Vec<u8>, ctx: &mut PluginCtx) {
        if let Some(enc) = ctx.response_encoding.take() {
            match decode(&enc, body) {
                Some(plain) => *body = plain,
                None => {
                    log::warn!("{NAME}: cannot decode a {enc} body: not masked");
                    return;
                }
            }
        }
        if body.is_empty() {
            return;
        }
        match self.mask_body(body) {
            Some(masked) => *body = masked,
            None => log::warn!("{NAME}: the body is not JSON: not masked"),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn masked(rules: Value, doc: Value) -> Value {
        let p = DataMasking::from_conf(&json!({ "rules": rules })).unwrap();
        serde_json::from_slice(&p.mask_body(doc.to_string().as_bytes()).unwrap()).unwrap()
    }

    #[test]
    fn paths_parse_like_the_lua_plugin() {
        let seg = |f: &str, w| Segment {
            field: f.into(),
            wildcard: w,
        };
        assert_eq!(parse_path("$.a.b"), [seg("a", false), seg("b", false)]);
        assert_eq!(
            parse_path("$.data[*].email"),
            [seg("data", true), seg("email", false)]
        );
        assert_eq!(
            parse_path("deep..inner"),
            [seg("deep", false), seg("inner", false)]
        );
        assert_eq!(parse_path("$a"), [seg("a", false)]);
        assert_eq!(parse_path("$"), []);
        assert_eq!(parse_path("$.[*]"), [seg("[*]", false)]);
    }

    #[test]
    fn strategies_mask_as_in_lua() {
        let doc = json!({"cpf": "123", "email": "joana@example.com", "one": "j@x",
            "noat": "x", "atfirst": "@x", "phone": "+55 11 99999-0000", "local": "11987654321",
            "few": "12-34", "card": "4111111111111111", "n": 12345, "pi": std::f64::consts::PI,
            "nil": null, "yes": true, "short": "ab", "url": "http://x/y"});
        let r = |path: &str, strategy: &str| json!({"path": path, "strategy": strategy});
        let out = masked(
            json!([r("$.cpf", "full"), r("$.email", "email"), r("$.one", "email"),
                r("$.noat", "email"), r("$.atfirst", "email"), r("$.phone", "phone"),
                r("$.local", "phone"), r("$.few", "phone"), r("$.card", "partial"),
                {"path": "$.n", "strategy": "partial", "visible_chars": 2},
                r("$.pi", "partial"), {"path": "$.nil", "replacement": "[null]"},
                r("$.yes", "email"), r("$.short", "partial"), r("$.url", "hash"),
                r("$.absent.x", "full")]),
            doc,
        );
        assert_eq!(out["cpf"], "***");
        assert_eq!(out["email"], "j****@example.com");
        assert_eq!(out["one"], "*@x");
        assert_eq!(out["noat"], "***");
        assert_eq!(out["atfirst"], "***");
        assert_eq!(out["phone"], "+55 1* *****-0000");
        assert_eq!(out["local"], "11*****4321");
        assert_eq!(out["few"], "*****");
        assert_eq!(out["card"], "************1111");
        assert_eq!(out["n"], "***45");
        assert_eq!(out["pi"], "***********5898");
        assert_eq!(out["nil"], "[null]");
        assert_eq!(out["yes"], "***");
        assert_eq!(out["short"], "**");
        assert_eq!(
            out["url"],
            "sha256:84a097c0fa8c92edef5d511b7ea40ba34a619bd4eda787bfed43b9757f307fc1"
        );
        assert!(out.get("absent").is_none());
    }

    #[test]
    fn wildcards_walk_arrays() {
        let doc = json!({"data": [{"email": "a@b.co"}, {"email": "bad"}, 5],
            "tags": ["x", {"z": 1}], "obj": {}, "s": "text"});
        let out = masked(
            json!([{"path": "$.data[*].email", "strategy": "email"},
                {"path": "$.tags[*]", "replacement": "[x]"}, {"path": "$.obj[*]"},
                {"path": "$.s[*]"}]),
            doc,
        );
        assert_eq!(
            out["data"],
            json!([{"email": "*@b.co"}, {"email": "***"}, 5])
        );
        assert_eq!(out["tags"], json!(["[x]", "[x]"]));
        assert_eq!(out["obj"], json!({}));
        assert_eq!(out["s"], "text");
    }

    #[test]
    fn only_json_of_the_configured_types_is_masked() {
        let p = DataMasking::from_conf(&json!({"rules": [{"path": "$.a"}]})).unwrap();
        assert!(p.masks(Some("application/json; charset=utf-8")));
        assert!(!p.masks(Some("text/html")));
        assert!(!p.masks(None));
        assert_eq!(p.mask_body(b"not json"), None);
        // raw control characters in strings are accepted, as by cjson
        assert_eq!(
            p.mask_body(b"{\"a\":\"x\",\"b\":\"t\tab\"}").unwrap(),
            br#"{"a":"***","b":"t\tab"}"#
        );
        assert_eq!(p.mask_body(b"[{\"a\":1}]").unwrap(), b"[{\"a\":1}]");
        assert!(DataMasking::from_conf(&json!({"rules": []})).is_err());
        assert!(
            DataMasking::from_conf(&json!({"rules": [{"path": "$.a", "strategy": "x"}]})).is_err()
        );
    }
}
