// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `response-rewrite`: changes the status, headers and body of responses,
//! proxied or answered by a plugin, optionally only those matching `vars`.

use crate::expr::Expr;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, RequestInfo, ResponseHeader,
};
use crate::vars::Template;
use base64::Engine;
use log::warn;
use regex::bytes::{Regex, RegexBuilder};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{Map, Value};
use std::io::Read;

const NAME: &str = "response-rewrite";

#[derive(Deserialize, JsonSchema)]
struct FilterConf {
    regex: String,
    replace: String,
    #[serde(default = "default_scope")]
    #[schemars(extend("enum" = ["once", "global"]))]
    scope: String,
    #[serde(default = "default_options")]
    options: String,
}

fn default_scope() -> String {
    "once".into()
}
fn default_options() -> String {
    "jo".into()
}
fn default_max() -> usize {
    64 << 20
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[serde(default = "default_max")]
    max_resp_body_size: usize,
    headers: Option<Map<String, Value>>,
    body: Option<String>,
    #[serde(default)]
    body_base64: bool,
    #[schemars(range(min = 200, max = 598))]
    status_code: Option<u16>,
    vars: Option<Value>,
    filters: Option<Vec<FilterConf>>,
}

/// One piece of an `ngx.re.sub` replacement template.
#[derive(Debug)]
enum Part {
    Lit(Vec<u8>),
    Group(usize),
}

/// `ngx.re.sub` / `ngx.re.gsub` over the response body.
#[derive(Debug)]
struct Filter {
    re: Regex,
    replace: Vec<Part>,
    global: bool,
}

#[derive(Debug, Default)]
struct Headers {
    add: Vec<(String, Template)>,
    set: Vec<(String, Template)>,
    remove: Vec<String>,
}

#[derive(Debug)]
pub struct ResponseRewrite {
    status: Option<u16>,
    headers: Headers,
    body: Option<Vec<u8>>,
    filters: Vec<Filter>,
    vars: Option<Expr>,
    max_body: usize,
}

/// `$N`, `${N}` and `$$` as in nginx's replacement templates.
fn template(t: &str) -> Vec<Part> {
    let mut parts = Vec::new();
    let mut lit = Vec::new();
    let mut rest = t;
    while let Some(i) = rest.find('$') {
        lit.extend_from_slice(&rest.as_bytes()[..i]);
        let after = &rest[i + 1..];
        let digits = after.len() - after.trim_start_matches(|c: char| c.is_ascii_digit()).len();
        let group = if digits > 0 {
            Some((&after[..digits], digits))
        } else {
            after
                .strip_prefix('{')
                .and_then(|b| b.split_once('}'))
                .filter(|(n, _)| !n.is_empty() && n.bytes().all(|c| c.is_ascii_digit()))
                .map(|(n, _)| (n, n.len() + 2))
        };
        if let Some(stripped) = after.strip_prefix('$') {
            lit.push(b'$');
            rest = stripped;
        } else if let Some((n, used)) = group {
            if !lit.is_empty() {
                parts.push(Part::Lit(std::mem::take(&mut lit)));
            }
            parts.push(Part::Group(n.parse().unwrap_or(usize::MAX)));
            rest = &after[used..];
        } else {
            lit.push(b'$');
            rest = after;
        }
    }
    lit.extend_from_slice(rest.as_bytes());
    if !lit.is_empty() {
        parts.push(Part::Lit(lit));
    }
    parts
}

/// Compiles a PCRE pattern with `ngx.re` options (`i`, `m`, `s`, `x`, `u`;
/// `j`, `o`, `d` change nothing here; `a` anchors at the start).
fn compile(pattern: &str, options: &str) -> Result<Regex, String> {
    let mut b = RegexBuilder::new(pattern);
    // Without `u`, PCRE works on bytes: \w and friends are ASCII.
    b.unicode(false);
    let mut anchored = false;
    for o in options.chars() {
        match o {
            'i' => {
                b.case_insensitive(true);
            }
            'm' => {
                b.multi_line(true);
            }
            's' => {
                b.dot_matches_new_line(true);
            }
            'x' => {
                b.ignore_whitespace(true);
            }
            'u' => {
                b.unicode(true);
            }
            'a' => anchored = true,
            'j' | 'o' | 'd' | 'J' | 'U' => {}
            other => return Err(format!("unknown regex option {other}")),
        }
    }
    if anchored {
        let mut a = RegexBuilder::new(&format!("^(?:{pattern})"));
        a.unicode(options.contains('u'))
            .case_insensitive(options.contains('i'))
            .multi_line(options.contains('m'))
            .dot_matches_new_line(options.contains('s'))
            .ignore_whitespace(options.contains('x'));
        b = a;
    }
    b.build().map_err(|e| e.to_string())
}

fn header_value(field: &str, v: &Value) -> Result<Template, BuildError> {
    match v {
        Value::String(s) => Ok(Template::parse(s)),
        Value::Number(n) => Ok(Template::parse(&n.to_string())),
        _ => Err(invalid(
            NAME,
            format!("header {field} must be a string or number"),
        )),
    }
}

fn headers(conf: Map<String, Value>) -> Result<Headers, BuildError> {
    let structured = ["add", "set", "remove"]
        .iter()
        .any(|k| matches!(conf.get(*k), Some(Value::Array(_) | Value::Object(_))));
    let mut out = Headers::default();
    if !structured {
        if conf.is_empty() {
            return Err(invalid(NAME, "headers must not be empty"));
        }
        for (field, v) in &conf {
            if field.contains(':') {
                return Err(invalid(NAME, format!("invalid header name {field}")));
            }
            out.set.push((field.clone(), header_value(field, v)?));
        }
        return Ok(out);
    }
    let add_form = Regex::new(r"^([^:\s]+)\s*:\s*([^:]+)$").expect("valid");
    let add_schema = Regex::new(r"^[^:]+:[^:]*[^/]$").expect("valid");
    let strings = |key: &str| -> Result<Vec<String>, BuildError> {
        match conf.get(key) {
            None => Ok(Vec::new()),
            Some(Value::Array(a)) if !a.is_empty() => a
                .iter()
                .map(|v| {
                    v.as_str()
                        .map(str::to_string)
                        .ok_or_else(|| invalid(NAME, format!("headers.{key} must hold strings")))
                })
                .collect(),
            Some(_) => Err(invalid(
                NAME,
                format!("headers.{key} must be a non-empty array"),
            )),
        }
    };
    for line in strings("add")? {
        let caps = add_schema
            .is_match(line.as_bytes())
            .then(|| add_form.captures(line.as_bytes()))
            .flatten()
            .ok_or_else(|| invalid(NAME, format!("invalid header to add: {line}")))?;
        let field = String::from_utf8_lossy(&caps[1]).into_owned();
        let value = String::from_utf8_lossy(&caps[2]).into_owned();
        out.add.push((field, Template::parse(&value)));
    }
    match conf.get("set") {
        None => {}
        Some(Value::Object(set)) if !set.is_empty() => {
            for (field, v) in set {
                if field.contains(':') {
                    return Err(invalid(NAME, format!("invalid header name {field}")));
                }
                out.set.push((field.clone(), header_value(field, v)?));
            }
        }
        Some(_) => return Err(invalid(NAME, "headers.set must be a non-empty object")),
    }
    for field in strings("remove")? {
        if field.contains(':') {
            return Err(invalid(NAME, format!("invalid header to remove: {field}")));
        }
        out.remove.push(field);
    }
    Ok(out)
}

impl ResponseRewrite {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.max_resp_body_size == 0 {
            return Err(invalid(NAME, "max_resp_body_size must be at least 1"));
        }
        if c.status_code.is_some_and(|s| !(200..=598).contains(&s)) {
            return Err(invalid(NAME, "status_code must be 200 to 598"));
        }
        if c.body.is_some() && c.filters.is_some() {
            return Err(invalid(NAME, "body and filters cannot be used together"));
        }
        let body = match (c.body, c.body_base64) {
            (Some(b), true) if !b.is_empty() => Some(
                base64::engine::general_purpose::STANDARD
                    .decode(b.trim())
                    .map_err(|_| invalid(NAME, "invalid base64 content"))?,
            ),
            (_, true) => return Err(invalid(NAME, "invalid base64 content")),
            (b, false) => b.map(String::into_bytes),
        };
        let filters = match c.filters {
            Some(list) if list.is_empty() => {
                return Err(invalid(NAME, "filters must not be empty"))
            }
            Some(list) => list
                .into_iter()
                .map(|f| {
                    if f.regex.is_empty() {
                        return Err(invalid(NAME, "filter regex must not be empty"));
                    }
                    let global = match f.scope.as_str() {
                        "once" => false,
                        "global" => true,
                        other => return Err(invalid(NAME, format!("unknown scope {other}"))),
                    };
                    let re = compile(&f.regex, &f.options).map_err(|e| {
                        invalid(
                            NAME,
                            format!("regex \"{}\" validation failed: {e}", f.regex),
                        )
                    })?;
                    Ok(Filter {
                        re,
                        replace: template(&f.replace),
                        global,
                    })
                })
                .collect::<Result<_, _>>()?,
            None => Vec::new(),
        };
        let vars = c
            .vars
            .map(|v| {
                Expr::compile(&v).map_err(|e| {
                    invalid(
                        NAME,
                        format!("failed to validate the 'vars' expression: {e}"),
                    )
                })
            })
            .transpose()?;
        Ok(ResponseRewrite {
            status: c.status_code,
            headers: c.headers.map(headers).transpose()?.unwrap_or_default(),
            body,
            filters,
            vars,
            max_body: c.max_resp_body_size,
        })
    }

    fn rewrites_body(&self) -> bool {
        self.body.is_some() || !self.filters.is_empty()
    }
}

impl Filter {
    fn apply(&self, body: &[u8]) -> Vec<u8> {
        let mut out = Vec::with_capacity(body.len());
        let mut last = 0;
        for caps in self.re.captures_iter(body) {
            let whole = caps.get(0).expect("group 0");
            out.extend_from_slice(&body[last..whole.start()]);
            for part in &self.replace {
                match part {
                    Part::Lit(l) => out.extend_from_slice(l),
                    Part::Group(n) => {
                        if let Some(m) = caps.get(*n) {
                            out.extend_from_slice(m.as_bytes());
                        }
                    }
                }
            }
            last = whole.end();
            if !self.global {
                break;
            }
        }
        out.extend_from_slice(&body[last..]);
        out
    }
}

/// The body without its content encoding, when this gateway can decode it.
pub(crate) fn decode(encoding: &str, body: &[u8]) -> Option<Vec<u8>> {
    let mut out = Vec::new();
    match encoding.trim().to_ascii_lowercase().as_str() {
        "identity" => return Some(body.to_vec()),
        "gzip" | "x-gzip" => flate2::read::MultiGzDecoder::new(body)
            .read_to_end(&mut out)
            .ok()?,
        // zlib, as RFC 9110 has it, or the raw deflate some servers send
        "deflate" => match flate2::read::ZlibDecoder::new(body).read_to_end(&mut out) {
            Ok(n) => n,
            Err(_) => {
                out.clear();
                flate2::read::DeflateDecoder::new(body)
                    .read_to_end(&mut out)
                    .ok()?
            }
        },
        "br" => brotli::Decompressor::new(body, 4096)
            .read_to_end(&mut out)
            .ok()?,
        _ => return None,
    };
    Some(out)
}

/// Whether [`decode`] knows `encoding`.
pub(crate) fn decodable(encoding: &str) -> bool {
    matches!(
        encoding.trim().to_ascii_lowercase().as_str(),
        "identity" | "gzip" | "x-gzip" | "deflate" | "br"
    )
}

impl Plugin for ResponseRewrite {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        899
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        Outcome::Continue
    }
    fn request_phase(&self) -> bool {
        false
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
        if let Some(vars) = &self.vars {
            if !vars.eval(&|name| crate::vars::get_response(name, req, ctx, resp)) {
                return None;
            }
        }
        if let Some(status) = self.status {
            if let Err(e) = resp.set_status(status) {
                warn!("{NAME}: cannot set status {status}: {e}");
            }
        }
        // Header values see the new status, as in APISIX.
        let lookup = |name: &str| crate::vars::get_response(name, req, ctx, resp);
        let resolve = |t: &Template| t.resolve(&lookup).0;
        let add: Vec<_> = self
            .headers
            .add
            .iter()
            .map(|(k, t)| (k, resolve(t)))
            .collect();
        let set: Vec<_> = self
            .headers
            .set
            .iter()
            .map(|(k, t)| (k, resolve(t)))
            .collect();
        if self.rewrites_body() {
            ctx.response_encoding = resp
                .headers
                .get("content-encoding")
                .and_then(|v| v.to_str().ok())
                .map(str::to_string);
            for h in [
                "content-length",
                "content-encoding",
                "last-modified",
                "etag",
            ] {
                resp.remove_header(h);
            }
        }
        for (k, v) in add {
            if let Err(e) = resp.append_header(k.clone(), v) {
                warn!("{NAME}: cannot add header {k}: {e}");
            }
        }
        for (k, v) in set {
            if let Err(e) = resp.insert_header(k.clone(), v) {
                warn!("{NAME}: cannot set header {k}: {e}");
            }
        }
        for k in &self.headers.remove {
            resp.remove_header(k.as_str());
        }
        self.rewrites_body().then_some(self.max_body)
    }

    fn body_filter(&self, body: &mut Vec<u8>, ctx: &mut PluginCtx) {
        if let Some(new) = &self.body {
            *body = new.clone();
            return;
        }
        if let Some(enc) = ctx.response_encoding.take() {
            match decode(&enc, body) {
                Some(plain) => *body = plain,
                None => {
                    warn!("{NAME}: filters skipped, cannot decode content encoding {enc}");
                    return;
                }
            }
        }
        for f in &self.filters {
            *body = f.apply(body);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn plugin(conf: Value) -> ResponseRewrite {
        ResponseRewrite::from_conf(&conf).unwrap()
    }

    fn upstream(status: u16, headers: &[(&'static str, &str)]) -> ResponseHeader {
        let mut r = ResponseHeader::build(status, None).unwrap();
        for (k, v) in headers {
            r.append_header(*k, *v).unwrap();
        }
        r
    }

    fn header<'a>(r: &'a ResponseHeader, name: &str) -> Vec<&'a str> {
        r.headers
            .get_all(name)
            .iter()
            .map(|v| v.to_str().unwrap())
            .collect()
    }

    /// Runs the header and body phases on a response from the upstream.
    fn rewrite(p: &ResponseRewrite, req: &Req, resp: &mut ResponseHeader, body: &[u8]) -> Vec<u8> {
        let mut ctx = PluginCtx {
            upstream_status: Some(resp.status.as_u16()),
            ..Default::default()
        };
        let mut body = body.to_vec();
        if let Some(limit) = p.header_filter(&req.info(), resp, &mut ctx) {
            body.truncate(limit);
            p.body_filter(&mut body, &mut ctx);
        }
        body
    }

    #[test]
    fn replaces_status_headers_and_body() {
        let p = plugin(json!({"status_code": 202, "body": "{\"ok\":true}",
            "headers": {"X-Server": "gw", "X-Num": 7}}));
        assert!(p.on_response());
        let mut resp = upstream(
            200,
            &[
                ("content-length", "5"),
                ("content-encoding", "gzip"),
                ("etag", "\"e\""),
                ("last-modified", "Mon, 01 Jan 2024 00:00:00 GMT"),
                ("x-server", "up"),
            ],
        );
        let body = rewrite(&p, &Req::get("/"), &mut resp, b"hello");
        assert_eq!(resp.status.as_u16(), 202);
        assert_eq!(body, b"{\"ok\":true}");
        assert_eq!(header(&resp, "x-server"), ["gw"]);
        assert_eq!(header(&resp, "x-num"), ["7"]);
        for gone in [
            "content-length",
            "content-encoding",
            "etag",
            "last-modified",
        ] {
            assert!(header(&resp, gone).is_empty(), "{gone}");
        }
    }

    #[test]
    fn headers_only_leave_the_body_alone() {
        let p = plugin(json!({"headers": {
            "add": ["Set-Cookie: a=1", "X-Via: $remote_addr"],
            "set": {"X-Up": "$upstream_status $http_x_in"},
            "remove": ["X-Secret"]}}));
        let mut resp = upstream(
            200,
            &[
                ("set-cookie", "s=0"),
                ("x-secret", "k"),
                ("content-length", "2"),
            ],
        );
        let mut ctx = PluginCtx {
            upstream_status: Some(200),
            ..Default::default()
        };
        let req = Req::get("/").header("x-in", "v");
        assert_eq!(p.header_filter(&req.info(), &mut resp, &mut ctx), None);
        assert_eq!(header(&resp, "set-cookie"), ["s=0", "a=1"]);
        assert_eq!(header(&resp, "x-via"), ["10.0.0.1"]);
        assert_eq!(header(&resp, "x-up"), ["200 v"]);
        assert!(header(&resp, "x-secret").is_empty());
        assert_eq!(header(&resp, "content-length"), ["2"]);
    }

    #[test]
    fn vars_select_the_responses_to_rewrite() {
        let p = plugin(json!({"vars": [["status", "==", 500]], "body": "sorry",
            "status_code": 503}));
        let mut ok = upstream(200, &[]);
        assert_eq!(rewrite(&p, &Req::get("/"), &mut ok, b"fine"), b"fine");
        assert_eq!(ok.status.as_u16(), 200);
        let mut failed = upstream(500, &[]);
        assert_eq!(rewrite(&p, &Req::get("/"), &mut failed, b"trace"), b"sorry");
        assert_eq!(failed.status.as_u16(), 503);
    }

    #[test]
    fn filters_substitute_like_ngx_re() {
        let p = plugin(json!({"filters": [
            {"regex": "(\\w+)@example\\.com", "replace": "$1@hidden"},
            {"regex": "SECRET", "replace": "***", "scope": "global", "options": "jio"}
        ]}));
        let body = rewrite(
            &p,
            &Req::get("/"),
            &mut upstream(200, &[]),
            b"ann@example.com bob@example.com secret Secret",
        );
        assert_eq!(body, b"ann@hidden bob@example.com *** ***");
    }

    #[test]
    fn filters_see_the_decompressed_body() {
        use flate2::{write::GzEncoder, Compression};
        use std::io::Write;
        let mut gz = GzEncoder::new(Vec::new(), Compression::default());
        gz.write_all(b"token=abc").unwrap();
        let zipped = gz.finish().unwrap();
        let p = plugin(json!({"filters": [{"regex": "abc", "replace": "xyz"}]}));
        let mut resp = upstream(200, &[("content-encoding", "gzip")]);
        assert_eq!(
            rewrite(&p, &Req::get("/"), &mut resp, &zipped),
            b"token=xyz"
        );
        assert!(header(&resp, "content-encoding").is_empty());
    }

    #[test]
    fn filters_see_brotli_and_deflate_bodies_decompressed() {
        use flate2::{write::DeflateEncoder, write::ZlibEncoder, Compression};
        use std::io::Write;
        let p = plugin(json!({"filters": [{"regex": "abc", "replace": "xyz"}]}));
        let mut zlib = ZlibEncoder::new(Vec::new(), Compression::default());
        zlib.write_all(b"token=abc").unwrap();
        // servers also send raw deflate under the same name
        let mut raw = DeflateEncoder::new(Vec::new(), Compression::default());
        raw.write_all(b"token=abc").unwrap();
        let mut br = brotli::CompressorWriter::new(Vec::new(), 4096, 5, 22);
        br.write_all(b"token=abc").unwrap();
        let br = br.into_inner();
        for (enc, body) in [
            ("deflate", zlib.finish().unwrap()),
            ("deflate", raw.finish().unwrap()),
            ("br", br),
        ] {
            let mut resp = upstream(200, &[("content-encoding", enc)]);
            assert_eq!(
                rewrite(&p, &Req::get("/"), &mut resp, &body),
                b"token=xyz",
                "{enc}"
            );
            assert!(header(&resp, "content-encoding").is_empty());
        }
    }

    #[test]
    fn filters_work_on_at_most_max_resp_body_size() {
        let p = plugin(json!({"max_resp_body_size": 4,
            "filters": [{"regex": "a", "replace": "b", "scope": "global"}]}));
        assert_eq!(
            rewrite(&p, &Req::get("/"), &mut upstream(200, &[]), b"aaaaaa"),
            b"bbbb"
        );
    }

    #[test]
    fn base64_body() {
        let p = plugin(json!({"body": "aGVsbG8=", "body_base64": true}));
        assert_eq!(
            rewrite(&p, &Req::get("/"), &mut upstream(200, &[]), b"x"),
            b"hello"
        );
    }

    #[test]
    fn header_values_see_the_new_status() {
        let p = plugin(json!({"status_code": 418, "headers": {"X-Status": "$status"}}));
        let mut resp = upstream(200, &[]);
        rewrite(&p, &Req::get("/"), &mut resp, b"");
        assert_eq!(header(&resp, "x-status"), ["418"]);
    }

    #[test]
    fn invalid_configurations() {
        for conf in [
            json!({"body": "a", "filters": [{"regex": "a", "replace": "b"}]}),
            json!({"body": "%%%", "body_base64": true}),
            json!({"body_base64": true}),
            json!({"status_code": 199}),
            json!({"status_code": 599}),
            json!({"filters": []}),
            json!({"filters": [{"regex": "", "replace": "b"}]}),
            json!({"filters": [{"regex": "(", "replace": "b"}]}),
            json!({"filters": [{"regex": "a", "replace": "b", "scope": "all"}]}),
            json!({"headers": {"add": ["no-colon"]}}),
            json!({"headers": {"remove": ["X: y"]}}),
            json!({"headers": {"X-A": true}}),
            json!({"vars": [["status", "==", 200], "x"]}),
        ] {
            assert!(
                matches!(
                    ResponseRewrite::from_conf(&conf),
                    Err(BuildError::Invalid(_))
                ),
                "{conf}"
            );
        }
    }
}
