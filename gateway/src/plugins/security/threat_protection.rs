//! `threat-protection` (FuseOne's own, wave 2), ported from
//! `custom-plugins/`: refuses requests whose body is too large, whose
//! query arguments, headers or body match SQL injection or XSS patterns,
//! or whose JSON body goes over structure limits.
//!
//! It behaves as the Lua plugin does: the first threat found answers 403
//! (or, with `action: log`, is logged and ends the checks); JSON nested
//! deeper than cjson decodes (1000 levels) is not checked.

use crate::plugins::request_validation::decode_form;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use regex::bytes::RegexSet;
use serde::Deserialize;
use serde_json::Value;
use std::sync::LazyLock;

const NAME: &str = "threat-protection";

/// Matched case-insensitively, as PCRE without UTF-8 (`\s`, `\w` ASCII).
const SQL_PATTERNS: &[&str] = &[
    r"'\s*OR\s+.*=",
    r"'\s*OR\s+'.*'",
    r"UNION\s+SELECT",
    r";\s*DROP\s",
    r";\s*DELETE\s",
    r";\s*UPDATE\s",
    r";\s*INSERT\s",
    r"--\s",
    r"/\*.*\*/",
    r"'\s*;\s*",
    r"EXEC\s*\(",
    r"xp_cmdshell",
    r"WAITFOR\s+DELAY",
    r"BENCHMARK\s*\(",
    r"SLEEP\s*\(",
];

const XSS_PATTERNS: &[&str] = &[
    r"<\s*script",
    r"javascript\s*:",
    r"on\w+\s*=",
    r"<\s*iframe",
    r"<\s*img[^>]+onerror",
    r"<\s*svg[^>]+onload",
    r"<\s*body[^>]+onload",
    r"<\s*embed",
    r"<\s*object",
    r#"<\s*link[^>]+rel\s*=\s*["']import"#,
    r"expression\s*\(",
    r"url\s*\(",
    r"eval\s*\(",
    r"document\.\w+",
    r"window\.\w+",
    r"\.innerHTML\s*=",
];

fn set(patterns: &[&str]) -> RegexSet {
    RegexSet::new(patterns.iter().map(|p| format!("(?i-u){p}"))).expect("valid patterns")
}

static SQL: LazyLock<RegexSet> = LazyLock::new(|| set(SQL_PATTERNS));
static XSS: LazyLock<RegexSet> = LazyLock::new(|| set(XSS_PATTERNS));

/// Nesting cjson decodes (its `decode_max_depth`).
const CJSON_MAX_DEPTH: usize = 1000;
/// Arguments and headers ngx.req.get_uri_args and get_headers return.
const NGX_MAX_ARGS: usize = 100;

fn yes() -> bool {
    true
}

#[derive(Deserialize, Default)]
struct JsonConf {
    max_depth: Option<i64>,
    max_array_length: Option<i64>,
    max_object_entries: Option<i64>,
    max_string_length: Option<i64>,
    max_body_size: Option<i64>,
}

#[derive(Deserialize)]
struct InjectionConf {
    #[serde(default = "yes")]
    sql_injection: bool,
    #[serde(default = "yes")]
    xss: bool,
    #[serde(default)]
    scan_headers: bool,
    #[serde(default = "yes")]
    scan_query: bool,
    #[serde(default = "yes")]
    scan_body: bool,
}

impl Default for InjectionConf {
    fn default() -> Self {
        serde_json::from_value(serde_json::json!({})).unwrap()
    }
}

#[derive(Deserialize)]
struct Conf {
    #[serde(default)]
    json: JsonConf,
    #[serde(default)]
    injection: InjectionConf,
    action: Option<String>,
}

pub struct ThreatProtection {
    max_depth: usize,
    max_array_length: usize,
    max_object_entries: usize,
    max_string_length: usize,
    max_body_size: usize,
    sql: bool,
    xss: bool,
    scan_headers: bool,
    scan_query: bool,
    scan_body: bool,
    log_only: bool,
}

impl ThreatProtection {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let limit = |name: &str, v: Option<i64>, default: i64, max: i64| {
            let v = v.unwrap_or(default);
            if v < 1 || v > max {
                return Err(invalid(
                    NAME,
                    format!("json.{name} must be between 1 and {max}"),
                ));
            }
            Ok(v as usize)
        };
        let log_only = match c.action.as_deref() {
            None | Some("reject") => false,
            Some("log") => true,
            Some(other) => {
                return Err(invalid(
                    NAME,
                    format!("action {other:?} is not reject or log"),
                ))
            }
        };
        let j = &c.json;
        Ok(ThreatProtection {
            max_depth: limit("max_depth", j.max_depth, 20, 1000)?,
            max_array_length: limit("max_array_length", j.max_array_length, 1000, i64::MAX)?,
            max_object_entries: limit("max_object_entries", j.max_object_entries, 500, i64::MAX)?,
            max_string_length: limit("max_string_length", j.max_string_length, 100_000, i64::MAX)?,
            max_body_size: limit("max_body_size", j.max_body_size, 1 << 20, i64::MAX)?,
            sql: c.injection.sql_injection,
            xss: c.injection.xss,
            scan_headers: c.injection.scan_headers,
            scan_query: c.injection.scan_query,
            scan_body: c.injection.scan_body,
            log_only,
        })
    }

    /// The pattern family `s` matches, if any (SQL first).
    fn injection(&self, s: &[u8]) -> Option<&'static str> {
        if s.is_empty() {
            return None;
        }
        if self.sql && SQL.is_match(s) {
            return Some("SQL injection pattern detected");
        }
        if self.xss && XSS.is_match(s) {
            return Some("XSS pattern detected");
        }
        None
    }

    /// The structure limit a JSON value breaks, if any (root at depth 1).
    fn structure(&self, v: &Value, depth: usize) -> Option<String> {
        if depth > self.max_depth {
            return Some(format!("JSON depth exceeds maximum of {}", self.max_depth));
        }
        let long = |s: &str| s.len() > self.max_string_length;
        match v {
            Value::String(s) if long(s) => Some(format!(
                "JSON string length exceeds maximum of {}",
                self.max_string_length
            )),
            Value::Array(a) => {
                if a.len() > self.max_array_length {
                    return Some(format!(
                        "JSON array length exceeds maximum of {}",
                        self.max_array_length
                    ));
                }
                a.iter().find_map(|item| self.structure(item, depth + 1))
            }
            Value::Object(o) => {
                for (count, (k, item)) in o.iter().enumerate() {
                    if count + 1 > self.max_object_entries {
                        return Some(format!(
                            "JSON object entries exceed maximum of {}",
                            self.max_object_entries
                        ));
                    }
                    if long(k) {
                        return Some(format!(
                            "JSON key length exceeds maximum of {}",
                            self.max_string_length
                        ));
                    }
                    if let Some(why) = self.structure(item, depth + 1) {
                        return Some(why);
                    }
                }
                None
            }
            _ => None,
        }
    }

    fn threat(&self, why: &str) -> Outcome {
        if self.log_only {
            log::warn!("{NAME}: {why} (log-only mode)");
            return Outcome::Continue;
        }
        Outcome::Reply(Reply::message(403, &format!("Threat detected: {why}")))
    }

    fn check(&self, req: &RequestInfo, ctx: &PluginCtx) -> Option<String> {
        let declared = req
            .header("content-length")
            .and_then(|v| v.trim().parse::<f64>().ok());
        if let Some(len) = declared.filter(|l| *l > self.max_body_size as f64) {
            return Some(format!(
                "Request body size ({} bytes) exceeds maximum of {}",
                crate::lua::lua_number(len),
                self.max_body_size
            ));
        }
        if self.scan_query {
            if let Some(q) = req.query {
                let first: Vec<&str> = q
                    .split('&')
                    .filter(|p| !p.is_empty())
                    .take(NGX_MAX_ARGS)
                    .collect();
                if let Value::Object(args) = decode_form(first.join("&").as_bytes()) {
                    for (name, v) in &args {
                        let values = match v {
                            Value::Array(list) => list.iter().collect(),
                            v => vec![v],
                        };
                        for v in values.into_iter().filter_map(Value::as_str) {
                            if let Some(why) = self.injection(v.as_bytes()) {
                                return Some(format!("{why} in query parameter '{name}'"));
                            }
                        }
                    }
                }
            }
        }
        if self.scan_headers {
            let mut names: Vec<&str> = Vec::new();
            for name in req.headers.keys() {
                if names.len() == NGX_MAX_ARGS {
                    break;
                }
                names.push(name.as_str());
            }
            for name in names {
                for v in req.headers.get_all(name) {
                    if let Some(why) = self.injection(v.as_bytes()) {
                        return Some(format!("{why} in header '{name}'"));
                    }
                }
            }
        }
        let body = ctx.request_body.as_ref()?;
        let size = body.declared.unwrap_or(0).max(body.data.len() as u64);
        if body.data.is_empty() {
            return None;
        }
        if !body.complete || size > self.max_body_size as u64 {
            return Some(format!(
                "Request body size ({size} bytes) exceeds maximum of {}",
                self.max_body_size
            ));
        }
        if self.scan_body {
            if let Some(why) = self.injection(&body.data) {
                return Some(format!("{why} in request body"));
            }
        }
        let json = req
            .header("content-type")
            .is_some_and(|ct| ct.contains("application/json"));
        if json && nesting(&body.data) <= CJSON_MAX_DEPTH {
            let mut de = serde_json::Deserializer::from_slice(&body.data);
            de.disable_recursion_limit();
            let parsed = serde::Deserialize::deserialize(&mut de).and_then(|v: Value| {
                de.end()?;
                Ok(v)
            });
            if let Ok(v) = parsed {
                return self.structure(&v, 1);
            }
        }
        None
    }
}

/// The deepest nesting of arrays and objects in a JSON text (strings
/// skipped), counted to decide whether cjson would decode it.
fn nesting(data: &[u8]) -> usize {
    let (mut depth, mut max, mut in_string, mut escaped) = (0usize, 0usize, false, false);
    for &b in data {
        if in_string {
            match b {
                _ if escaped => escaped = false,
                b'\\' => escaped = true,
                b'"' => in_string = false,
                _ => {}
            }
            continue;
        }
        match b {
            b'"' => in_string = true,
            b'[' | b'{' => {
                depth += 1;
                max = max.max(depth);
            }
            b']' | b'}' => depth = depth.saturating_sub(1),
            _ => {}
        }
    }
    max
}

impl Plugin for ThreatProtection {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        510
    }
    fn request_body_limit(&self) -> Option<usize> {
        // one byte more tells a body at the limit from a larger one; bodies
        // let through (log mode) are read whole to go upstream
        Some(
            self.max_body_size
                .saturating_add(1)
                .max(crate::proxy::REPLAY_LIMIT),
        )
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        match self.check(req, ctx) {
            Some(why) => self.threat(&why),
            None => Outcome::Continue,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::RequestBody;
    use serde_json::json;

    fn run(conf: Value, req: Req, body: Option<&str>) -> Option<String> {
        let p = ThreatProtection::from_conf(&conf).unwrap();
        let mut ctx = PluginCtx {
            request_body: body.map(|b| RequestBody {
                data: bytes::Bytes::copy_from_slice(b.as_bytes()),
                complete: true,
                declared: None,
            }),
            ..Default::default()
        };
        match p.access(&req.info(), &mut ctx, &Consumers::default()) {
            Outcome::Continue => None,
            Outcome::Reply(r) => {
                assert_eq!(r.status, 403);
                let v: Value = serde_json::from_str(&r.body).unwrap();
                Some(v["message"].as_str().unwrap().to_string())
            }
        }
    }

    fn query(q: &str) -> Option<String> {
        run(json!({}), Req::get(&format!("/?{q}")), None)
    }

    #[test]
    fn query_arguments_are_scanned_decoded() {
        assert_eq!(query("q=hello&page=2"), None);
        let sql = |name: &str| {
            Some(format!(
                "Threat detected: SQL injection pattern detected in query parameter '{name}'"
            ))
        };
        let xss = |name: &str| {
            Some(format!(
                "Threat detected: XSS pattern detected in query parameter '{name}'"
            ))
        };
        assert_eq!(query("user=%27%20OR%201%3D1"), sql("user"));
        assert_eq!(query("q=1+UNION+SELECT+password"), sql("q"));
        assert_eq!(query("q=SlEeP(5)"), sql("q"));
        assert_eq!(query("q=%3Cscript%3E"), xss("q"));
        assert_eq!(query("q=document.cookie"), xss("q"));
        assert_eq!(query("a=1&a=%3Cscript"), xss("a"));
        // a name without value is `true`, not scanned
        assert_eq!(query("%3Cscript%3E"), None);
        // only the first 100 arguments are read
        let many: Vec<String> = (0..100).map(|i| format!("k{i}=v")).collect();
        assert_eq!(query(&format!("{}&z=%3Cscript%3E", many.join("&"))), None);
    }

    #[test]
    fn headers_are_scanned_when_asked() {
        let req = || Req::get("/").header("x-q", "1; DROP TABLE x");
        assert_eq!(run(json!({}), req(), None), None);
        assert_eq!(
            run(json!({"injection": {"scan_headers": true}}), req(), None),
            Some("Threat detected: SQL injection pattern detected in header 'x-q'".into())
        );
    }

    #[test]
    fn bodies_are_scanned_and_json_structure_limited() {
        let limits = json!({"json": {"max_depth": 3, "max_array_length": 3,
            "max_object_entries": 3, "max_string_length": 5, "max_body_size": 200}});
        let post = |body: &str| {
            let req = Req::get("/")
                .method("POST")
                .header("content-type", "application/json; charset=utf-8");
            run(limits.clone(), req, Some(body))
        };
        let threat = |why: &str| Some(format!("Threat detected: {why}"));
        assert_eq!(post(r#"{"a":{"b":1}}"#), None);
        assert_eq!(
            post(r#"{"a":{"b":{"c":1}}}"#),
            threat("JSON depth exceeds maximum of 3")
        );
        assert_eq!(
            post("[1,2,3,4]"),
            threat("JSON array length exceeds maximum of 3")
        );
        assert_eq!(
            post(r#"{"a":1,"b":2,"c":3,"d":4}"#),
            threat("JSON object entries exceed maximum of 3")
        );
        assert_eq!(
            post(r#"["abcdef"]"#),
            threat("JSON string length exceeds maximum of 5")
        );
        assert_eq!(
            post(r#"{"abcdef":1}"#),
            threat("JSON key length exceeds maximum of 5")
        );
        assert_eq!(post(r#"{"a":{"b":{"c":"#), None, "not JSON: not checked");
        assert_eq!(
            post(&"x".repeat(201)),
            threat("Request body size (201 bytes) exceeds maximum of 200")
        );
        assert_eq!(
            post(r#"{"q":"1 UNION SELECT 2"}"#),
            threat("SQL injection pattern detected in request body")
        );
        // text bodies are scanned, not parsed; `.` stops at newlines
        let text = |body: &str| run(json!({}), Req::get("/").method("POST"), Some(body));
        assert_eq!(text(r#"{"a":{"b":{"c":{"d":1}}}}"#), None);
        assert_eq!(text("/* a\n b */"), None);
        assert_eq!(
            text("<svg x onload=1>"),
            threat("XSS pattern detected in request body")
        );
    }

    #[test]
    fn json_cjson_cannot_decode_is_not_checked() {
        let post = |n: usize| {
            let body = "[".repeat(n) + &"]".repeat(n);
            let req = Req::get("/")
                .method("POST")
                .header("content-type", "application/json");
            run(json!({}), req, Some(&body))
        };
        let deep = Some("Threat detected: JSON depth exceeds maximum of 20".to_string());
        assert_eq!(post(999), deep);
        assert_eq!(post(1000), deep);
        assert_eq!(post(1001), None);
    }

    #[test]
    fn a_declared_size_over_the_limit_or_log_only_mode() {
        let req = Req::get("/").method("POST").header("content-length", "300");
        assert_eq!(
            run(json!({"json": {"max_body_size": 200}}), req, None),
            Some("Threat detected: Request body size (300 bytes) exceeds maximum of 200".into())
        );
        assert_eq!(
            run(json!({"action": "log"}), Req::get("/?q=%3Cscript%3E"), None),
            None
        );
        assert!(ThreatProtection::from_conf(&json!({"json": {"max_depth": 1001}})).is_err());
        assert!(ThreatProtection::from_conf(&json!({"action": "drop"})).is_err());
    }
}
