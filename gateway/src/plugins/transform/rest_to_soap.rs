// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `rest-to-soap` (FuseOne's own, fuseone-gw only), after Gravitee's REST
//! to SOAP policy: the request reaches the upstream as a SOAP call, its
//! envelope rendered from a template.
//!
//! The template reads the gateway's variables (`$arg_id`, `${http_x}`,
//! `${ctx_name ?? default}`) and the JSON request body (`${$.a.b}`,
//! `${$.items[0].id}`, `${$['a b']}`); `$$` writes a dollar sign.
//! Gravitee's `{#jsonPath(#request.content, '$.a')}` is read as `${$.a}`.
//! Values are XML-escaped unless `escape` is off.
//!
//! The request is sent as a POST with the envelope as its body:
//! `text/xml` and `SOAPAction` for SOAP 1.1, `application/soap+xml` with
//! the action as a parameter for SOAP 1.2. The client's `SOAPAction` and
//! `Content-Encoding` are not sent, and nor is its query string unless
//! `preserve_query` is on.
//!
//! The body is read whole (up to `max_body_size`, else 413), as the
//! envelope replaces it; it is decoded as JSON only when the template
//! reads it (400 when it is missing or is not JSON). The body read is the
//! one earlier plugins left (script, request-validation).

use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use regex::Regex;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::sync::LazyLock;

const NAME: &str = "rest-to-soap";
const DEFAULT_MAX_BODY: i64 = 1 << 20;
const MAX_BODY: i64 = 64 << 20;

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
#[serde(deny_unknown_fields)]
struct Conf {
    /// Template of the SOAP envelope sent upstream.
    #[schemars(length(min = 1))]
    envelope: String,
    /// `1.1` (text/xml and SOAPAction) or `1.2` (application/soap+xml).
    #[schemars(extend("enum" = ["1.1", "1.2"], "default" = "1.1"))]
    soap_version: Option<String>,
    /// Template of the SOAP action.
    #[schemars(length(min = 1))]
    soap_action: Option<String>,
    /// The rendered XML is always sent as UTF-8.
    #[schemars(extend("default" = "utf-8", "pattern" = "^[uU][tT][fF]-8$"))]
    charset: Option<String>,
    /// Keep the request's query string.
    #[schemars(extend("default" = false))]
    preserve_query: Option<bool>,
    /// XML-escape the values written into the envelope.
    #[schemars(extend("default" = true))]
    escape: Option<bool>,
    /// Largest request body read, in bytes.
    #[schemars(range(min = 1, max = 67108864), extend("default" = 1048576))]
    max_body_size: Option<i64>,
}

/// A step of a body path: a field or an array index.
#[derive(Debug, Clone, PartialEq)]
enum Step {
    Key(String),
    Index(usize),
}

#[derive(Debug, Clone, PartialEq)]
enum Seg {
    Lit(String),
    Var {
        name: String,
        default: Option<String>,
    },
    Path {
        steps: Vec<Step>,
        default: Option<String>,
    },
}

/// A template of the envelope or the action.
#[derive(Debug, Clone, PartialEq)]
struct Template {
    segs: Vec<Seg>,
}

static GRAVITEE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"\{#jsonPath\(\s*#request\.content\s*,\s*'([^']*)'\s*\)\}").unwrap()
});

fn is_name_start(c: char) -> bool {
    c.is_ascii_alphabetic() || c == '_'
}

fn is_name(c: char) -> bool {
    c.is_ascii_alphanumeric() || c == '_'
}

/// A body path: `$`, then `.name`, `[0]` or `['name']` steps.
fn parse_path(path: &str) -> Result<Vec<Step>, String> {
    let bad = || format!("invalid body path `{path}`");
    let mut rest = path.strip_prefix('$').ok_or_else(bad)?;
    let mut steps = Vec::new();
    while !rest.is_empty() {
        if let Some(after) = rest.strip_prefix('.') {
            let end = after.find(['.', '[']).unwrap_or(after.len());
            let key = &after[..end];
            if key.is_empty() || key == "*" || key.contains([']', '\'', '"', ' ']) {
                return Err(bad());
            }
            steps.push(Step::Key(key.to_string()));
            rest = &after[end..];
        } else if let Some(after) = rest.strip_prefix('[') {
            let end = after.find(']').ok_or_else(bad)?;
            let inner = &after[..end];
            let quoted = inner
                .strip_prefix('\'')
                .and_then(|s| s.strip_suffix('\''))
                .or_else(|| inner.strip_prefix('"').and_then(|s| s.strip_suffix('"')));
            match quoted {
                Some(key) if !key.contains(['\'', '"']) => steps.push(Step::Key(key.to_string())),
                Some(_) => return Err(bad()),
                None if !inner.is_empty() && inner.bytes().all(|b| b.is_ascii_digit()) => {
                    steps.push(Step::Index(inner.parse().map_err(|_| bad())?));
                }
                None => return Err(bad()),
            }
            rest = &after[end + 1..];
        } else {
            return Err(bad());
        }
    }
    Ok(steps)
}

impl Template {
    fn parse(source: &str) -> Result<Template, String> {
        // Gravitee's alias becomes a path, checked as the others
        let source = GRAVITEE.replace_all(source, "$${$1}");
        if let Some(i) = source.find("{#") {
            let end = source[i..].find('}').map_or(source.len(), |e| i + e + 1);
            return Err(format!(
                "Gravitee expression `{}` is not supported: use ${{$.path}} or the gateway's variables",
                clip(&source[i..end])
            ));
        }
        let mut segs = Vec::new();
        let mut lit = String::new();
        let mut rest: &str = &source;
        while let Some(i) = rest.find('$') {
            lit.push_str(&rest[..i]);
            let after = &rest[i + 1..];
            if let Some(after) = after.strip_prefix('$') {
                lit.push('$');
                rest = after;
            } else if let Some(braced) = after.strip_prefix('{') {
                let end = braced
                    .find('}')
                    .ok_or_else(|| format!("`${{` without `}}` in `{}`", clip(rest)))?;
                let inner = &braced[..end];
                let (expr, default) = match inner.split_once("??") {
                    Some((e, d)) => (e.trim(), Some(d.trim().to_string())),
                    None => (inner.trim(), None),
                };
                if !lit.is_empty() {
                    segs.push(Seg::Lit(std::mem::take(&mut lit)));
                }
                if expr.starts_with('$') {
                    segs.push(Seg::Path {
                        steps: parse_path(expr)?,
                        default,
                    });
                } else if expr.starts_with(is_name_start) && expr.chars().all(is_name) {
                    segs.push(Seg::Var {
                        name: expr.to_string(),
                        default,
                    });
                } else {
                    return Err(format!("invalid variable `${{{inner}}}`"));
                }
                rest = &braced[end + 1..];
            } else if after.starts_with(is_name_start) {
                let end = after.find(|c| !is_name(c)).unwrap_or(after.len());
                if !lit.is_empty() {
                    segs.push(Seg::Lit(std::mem::take(&mut lit)));
                }
                segs.push(Seg::Var {
                    name: after[..end].to_string(),
                    default: None,
                });
                rest = &after[end..];
            } else {
                lit.push('$');
                rest = after;
            }
        }
        lit.push_str(rest);
        if !lit.is_empty() {
            segs.push(Seg::Lit(lit));
        }
        Ok(Template { segs })
    }

    fn reads_body(&self) -> bool {
        self.segs.iter().any(|s| matches!(s, Seg::Path { .. }))
    }

    fn literal(&self) -> Option<&str> {
        match self.segs.as_slice() {
            [] => Some(""),
            [Seg::Lit(s)] => Some(s),
            _ => None,
        }
    }

    /// The text, each value passed through `write`; defaults are written
    /// as the template has them.
    fn render(
        &self,
        var: &dyn Fn(&str) -> Option<String>,
        body: Option<&Value>,
        write: &dyn Fn(&mut String, &str) -> Result<(), Refusal>,
    ) -> Result<String, Refusal> {
        let mut out = String::new();
        for seg in &self.segs {
            let (value, default) = match seg {
                Seg::Lit(s) => {
                    out.push_str(s);
                    continue;
                }
                Seg::Var { name, default } => (var(name), default),
                Seg::Path { steps, default } => {
                    (body.and_then(|b| walk(b, steps)).and_then(text), default)
                }
            };
            match (value, default) {
                (Some(v), _) => write(&mut out, &v)?,
                (None, Some(d)) => out.push_str(d),
                (None, None) => {}
            }
        }
        Ok(out)
    }
}

fn clip(s: &str) -> &str {
    let end = s.char_indices().nth(40).map_or(s.len(), |(i, _)| i);
    &s[..end]
}

fn walk<'a>(mut v: &'a Value, steps: &[Step]) -> Option<&'a Value> {
    for step in steps {
        v = match step {
            Step::Key(k) => v.as_object()?.get(k)?,
            Step::Index(i) => v.as_array()?.get(*i)?,
        };
    }
    Some(v)
}

/// A JSON value as envelope text: strings as they are, numbers with their
/// digits, `null` as nothing, objects and lists as JSON.
fn text(v: &Value) -> Option<String> {
    match v {
        Value::Null => None,
        Value::String(s) => Some(s.clone()),
        other => Some(other.to_string()),
    }
}

/// Why a request is refused.
#[derive(Debug, PartialEq)]
enum Refusal {
    NotXmlText,
}

/// XML 1.0's characters (`Char`).
fn xml_char(c: char) -> bool {
    matches!(c, '\t' | '\n' | '\r' | '\u{20}'..='\u{D7FF}' | '\u{E000}'..='\u{FFFD}' | '\u{10000}'..='\u{10FFFF}')
}

/// Escaped for text and attribute values alike; tabs and line ends as
/// references, so a parser keeps them in attributes too.
fn escaped(out: &mut String, v: &str) -> Result<(), Refusal> {
    for c in v.chars() {
        match c {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&quot;"),
            '\'' => out.push_str("&apos;"),
            '\t' => out.push_str("&#9;"),
            '\n' => out.push_str("&#10;"),
            '\r' => out.push_str("&#13;"),
            c if xml_char(c) => out.push(c),
            _ => return Err(Refusal::NotXmlText),
        }
    }
    Ok(())
}

fn raw(out: &mut String, v: &str) -> Result<(), Refusal> {
    out.push_str(v);
    Ok(())
}

/// An action fits a quoted header parameter: printable, no `"` or `\`.
fn header_safe(action: &str) -> bool {
    action
        .chars()
        .all(|c| (c == ' ' || c.is_ascii_graphic()) && c != '"' && c != '\\')
}

pub struct RestToSoap {
    envelope: Template,
    action: Option<Template>,
    soap12: bool,
    charset: String,
    preserve_query: bool,
    escape: bool,
    max_body: usize,
    reads_body: bool,
}

impl RestToSoap {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.envelope.is_empty() {
            return Err(invalid(NAME, "envelope must not be empty"));
        }
        let envelope =
            Template::parse(&c.envelope).map_err(|e| invalid(NAME, format!("envelope: {e}")))?;
        let action = match &c.soap_action {
            Some(a) if a.is_empty() => return Err(invalid(NAME, "soap_action must not be empty")),
            Some(a) => {
                let t =
                    Template::parse(a).map_err(|e| invalid(NAME, format!("soap_action: {e}")))?;
                if t.literal().is_some_and(|l| !header_safe(l)) {
                    return Err(invalid(
                        NAME,
                        "soap_action must be printable ASCII without `\"` or `\\`",
                    ));
                }
                Some(t)
            }
            None => None,
        };
        let soap12 = match c.soap_version.as_deref() {
            None | Some("1.1") => false,
            Some("1.2") => true,
            Some(_) => return Err(invalid(NAME, "soap_version must be 1.1 or 1.2")),
        };
        let charset = c.charset.unwrap_or_else(|| "utf-8".into());
        if !charset.eq_ignore_ascii_case("utf-8") {
            return Err(invalid(NAME, "charset must be UTF-8"));
        }
        let max_body = c.max_body_size.unwrap_or(DEFAULT_MAX_BODY);
        if !(1..=MAX_BODY).contains(&max_body) {
            return Err(invalid(
                NAME,
                format!("max_body_size must be from 1 to {MAX_BODY}"),
            ));
        }
        let reads_body = envelope.reads_body() || action.as_ref().is_some_and(Template::reads_body);
        Ok(RestToSoap {
            envelope,
            action,
            soap12,
            charset,
            preserve_query: c.preserve_query.unwrap_or(false),
            escape: c.escape.unwrap_or(true),
            max_body: max_body as usize,
            reads_body,
        })
    }

    /// The body as plugins left it; whole, within the limit.
    fn body<'a>(&self, ctx: &'a PluginCtx) -> Result<Option<&'a [u8]>, Reply> {
        let too_large = || Reply::error(413, "the request body is over the size allowed");
        if let Some(b) = &ctx.upstream_body {
            if b.len() > self.max_body {
                return Err(too_large());
            }
            return Ok((!b.is_empty()).then_some(&b[..]));
        }
        ctx.body(self.max_body).map_err(|_| too_large())
    }
}

impl Plugin for RestToSoap {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        // after http-callout (405) and script (400): their variables and
        // body are there
        395
    }
    fn request_body_limit(&self) -> Option<usize> {
        Some(self.max_body)
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let body = match self.body(ctx) {
            Ok(b) => b,
            Err(reply) => return Outcome::Reply(reply),
        };
        let json = if self.reads_body {
            let Some(body) = body else {
                return Outcome::Reply(Reply::error(400, "the request body is missing"));
            };
            match serde_json::from_slice::<Value>(body) {
                Ok(v) => Some(v),
                Err(_) => return Outcome::Reply(Reply::error(400, "the request body is not JSON")),
            }
        } else {
            None
        };
        let var = |name: &str| crate::vars::get(name, req, ctx).map(|v| v.into_owned());
        let write: &dyn Fn(&mut String, &str) -> Result<(), Refusal> =
            if self.escape { &escaped } else { &raw };
        let envelope = match self.envelope.render(&var, json.as_ref(), write) {
            Ok(e) => e,
            Err(_) => {
                return Outcome::Reply(Reply::error(
                    400,
                    "the request holds characters XML cannot carry",
                ))
            }
        };
        let action = match &self.action {
            None => None,
            Some(t) => match t.render(&var, json.as_ref(), &raw) {
                Ok(a) if header_safe(&a) => Some(a),
                _ => {
                    return Outcome::Reply(Reply::error(
                        400,
                        "the SOAP action is not a valid header value",
                    ))
                }
            },
        };
        let charset = &self.charset;
        let content_type = match (self.soap12, &action) {
            (false, _) => format!("text/xml; charset={charset}"),
            (true, None) => format!("application/soap+xml; charset={charset}"),
            (true, Some(a)) => format!("application/soap+xml; charset={charset}; action=\"{a}\""),
        };
        ctx.set_request_header("Content-Type", &[content_type]);
        let soap_action = match (&action, self.soap12) {
            (Some(a), false) => vec![format!("\"{a}\"")],
            _ => Vec::new(),
        };
        ctx.set_request_header("SOAPAction", &soap_action);
        ctx.set_request_header("Content-Encoding", &[]);
        ctx.upstream_method = Some("POST".into());
        if !self.preserve_query {
            ctx.upstream_args = Some(String::new());
        }
        ctx.upstream_body = Some(envelope.into());
        Outcome::Continue
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::RequestBody;
    use serde_json::json;

    fn template(s: &str) -> Template {
        Template::parse(s).unwrap()
    }

    fn render(t: &str, body: Value) -> Result<String, Refusal> {
        template(t).render(
            &|n| match n {
                "arg_id" => Some("7".into()),
                "http_x_t" => Some("a<b".into()),
                _ => None,
            },
            Some(&body),
            &escaped,
        )
    }

    fn refused(conf: Value) -> String {
        match RestToSoap::from_conf(&conf) {
            Err(BuildError::Invalid(why)) => why,
            Err(_) => panic!("{conf}: not invalid"),
            Ok(_) => panic!("{conf}: accepted"),
        }
    }

    #[test]
    fn templates_read_variables_and_body_paths() {
        let body = json!({
            "user": {"name": "Ann & Bob", "id": 0.10, "tags": ["a", "b"], "nil": null,
                     "ok": true, "big": 12345678901234567890u64},
            "list": [{"id": "x1"}],
            "a b": "spaced",
        });
        let r = |t: &str| render(t, body.clone()).unwrap();
        assert_eq!(r("<id>$arg_id</id>"), "<id>7</id>");
        assert_eq!(r("<t>${http_x_t}</t>"), "<t>a&lt;b</t>");
        assert_eq!(r("<n>${$.user.name}</n>"), "<n>Ann &amp; Bob</n>");
        assert_eq!(
            r("${$.list[0].id}|${ $['a b'] }|${$[\"a b\"]}"),
            "x1|spaced|spaced"
        );
        assert_eq!(
            r("${$.user.id}|${$.user.ok}|${$.user.big}"),
            "0.1|true|12345678901234567890"
        );
        assert_eq!(r("${$.user.tags}"), "[&quot;a&quot;,&quot;b&quot;]");
        assert_eq!(
            r("[${$.user.nil}][${$.nope}][${$.list[3]}][$missing]"),
            "[][][][]"
        );
        assert_eq!(r("${$.nope ?? <none/>}|${missing??d}"), "<none/>|d");
        // Gravitee's expression
        assert_eq!(
            r("<n>{#jsonPath(#request.content, '$.user.name')}</n>"),
            "<n>Ann &amp; Bob</n>"
        );
        // dollars that are not variables
        assert_eq!(r("$$5 costs $5, $ and $"), "$5 costs $5, $ and $");
        assert_eq!(r("$arg_id.x"), "7.x");
        assert!(template("${$.a}").reads_body());
        assert!(!template("$arg_id").reads_body());
    }

    #[test]
    fn values_are_escaped_for_xml() {
        let mut out = String::new();
        escaped(&mut out, "<a href=\"x\">'&'</a>\t\n\r").unwrap();
        assert_eq!(
            out,
            "&lt;a href=&quot;x&quot;&gt;&apos;&amp;&apos;&lt;/a&gt;&#9;&#10;&#13;"
        );
        for bad in ["\u{0}", "\u{1b}", "\u{FFFE}", "\u{FFFF}"] {
            assert_eq!(
                escaped(&mut String::new(), bad),
                Err(Refusal::NotXmlText),
                "{bad:?}"
            );
        }
        assert!(escaped(&mut String::new(), "\u{10FFFF}é").is_ok());
    }

    #[test]
    fn invalid_templates_are_refused() {
        for (t, why) in [
            ("${", "without"),
            ("${$.a", "without"),
            ("${}", "invalid variable"),
            ("${a-b}", "invalid variable"),
            ("${$.}", "invalid body path"),
            ("${$.a[x]}", "invalid body path"),
            ("${$.a[*]}", "invalid body path"),
            ("${$.*}", "invalid body path"),
            ("${$a}", "invalid body path"),
            ("${$.a['b]}", "invalid body path"),
            ("{#request.headers['x'][0]}", "Gravitee expression"),
        ] {
            let e = Template::parse(t).unwrap_err();
            assert!(e.contains(why), "{t}: {e}");
        }
    }

    #[test]
    fn the_configuration_is_checked() {
        assert!(refused(json!({})).contains("envelope"));
        assert!(refused(json!({"envelope": ""})).contains("envelope"));
        assert!(refused(json!({"envelope": "${"})).contains("envelope"));
        assert!(refused(json!({"envelope": "x", "soap_version": "1.3"})).contains("soap_version"));
        assert!(refused(json!({"envelope": "x", "soap_action": ""})).contains("soap_action"));
        assert!(refused(json!({"envelope": "x", "soap_action": "a\"b"})).contains("soap_action"));
        assert!(refused(json!({"envelope": "x", "charset": "utf-8\r\nx: y"})).contains("charset"));
        assert!(refused(json!({"envelope": "x", "max_body_size": 0})).contains("max_body_size"));
        assert!(
            refused(json!({"envelope": "x", "max_body_size": 67108865})).contains("max_body_size")
        );
        assert!(refused(json!({"envelope": "x", "envelope_xml": 1})).contains("envelope_xml"));
        let p = RestToSoap::from_conf(&json!({"envelope": "x"})).unwrap();
        assert_eq!(
            (
                p.soap12,
                p.charset.as_str(),
                p.preserve_query,
                p.escape,
                p.max_body
            ),
            (false, "utf-8", false, true, 1 << 20)
        );
        assert_eq!(p.request_body_limit(), Some(1 << 20));
    }

    fn run(conf: Value, req: &Req, body: Option<&str>) -> (Outcome, PluginCtx) {
        let p = RestToSoap::from_conf(&conf).unwrap();
        let mut ctx = PluginCtx {
            request_body: body.map(|b| RequestBody {
                data: bytes::Bytes::copy_from_slice(b.as_bytes()),
                complete: true,
                declared: Some(b.len() as u64),
            }),
            ..Default::default()
        };
        let out = p.access(&req.info(), &mut ctx, &Consumers::default());
        (out, ctx)
    }

    fn header(ctx: &PluginCtx, name: &str) -> Option<String> {
        ctx.set_headers
            .iter()
            .find(|(k, _)| k.eq_ignore_ascii_case(name))
            .map(|(_, v)| v.clone())
    }

    fn status(out: &Outcome) -> Option<u16> {
        match out {
            Outcome::Reply(r) => Some(r.status),
            Outcome::Continue => None,
        }
    }

    #[test]
    fn requests_become_soap_calls() {
        let conf = json!({
            "envelope": "<e><id>${$.id}</id><q>$arg_q</q></e>",
            "soap_action": "urn:Get/${$.op}",
        });
        let req = Req::get("/users?q=1&r=2")
            .method("PUT")
            .header("soapaction", "\"urn:Evil\"");
        let (out, ctx) = run(conf.clone(), &req, Some(r#"{"id": 7, "op": "User"}"#));
        assert_eq!(status(&out), None);
        assert_eq!(
            ctx.upstream_body.as_deref(),
            Some(&b"<e><id>7</id><q>1</q></e>"[..])
        );
        assert_eq!(ctx.upstream_method.as_deref(), Some("POST"));
        assert_eq!(ctx.upstream_args.as_deref(), Some(""));
        assert_eq!(
            header(&ctx, "content-type").as_deref(),
            Some("text/xml; charset=utf-8")
        );
        assert_eq!(
            header(&ctx, "soapaction").as_deref(),
            Some("\"urn:Get/User\"")
        );
        assert!(ctx
            .remove_headers
            .iter()
            .any(|h| h.eq_ignore_ascii_case("content-encoding")));

        // SOAP 1.2: the action in the Content-Type, the client's SOAPAction removed
        let mut v12 = conf.clone();
        v12["soap_version"] = json!("1.2");
        v12["charset"] = json!("UTF-8");
        v12["preserve_query"] = json!(true);
        let (_, ctx) = run(v12, &req, Some(r#"{"id": 7, "op": "User"}"#));
        assert_eq!(
            header(&ctx, "content-type").as_deref(),
            Some("application/soap+xml; charset=UTF-8; action=\"urn:Get/User\"")
        );
        assert_eq!(header(&ctx, "soapaction"), None);
        assert!(ctx
            .remove_headers
            .iter()
            .any(|h| h.eq_ignore_ascii_case("soapaction")));
        assert_eq!(ctx.upstream_args, None);

        // no action configured: none sent, the client's removed
        let (_, ctx) = run(json!({"envelope": "<e/>"}), &req, None);
        assert_eq!(header(&ctx, "soapaction"), None);
        assert!(ctx
            .remove_headers
            .iter()
            .any(|h| h.eq_ignore_ascii_case("soapaction")));
        assert_eq!(ctx.upstream_body.as_deref(), Some(&b"<e/>"[..]));
        let (_, ctx) = run(
            json!({"envelope": "<e/>", "soap_version": "1.2"}),
            &req,
            None,
        );
        assert_eq!(
            header(&ctx, "content-type").as_deref(),
            Some("application/soap+xml; charset=utf-8")
        );
    }

    #[test]
    fn requests_that_are_refused() {
        let reads = json!({"envelope": "<e>${$.id}</e>"});
        let req = Req::get("/").method("POST");
        assert_eq!(status(&run(reads.clone(), &req, None).0), Some(400));
        assert_eq!(status(&run(reads.clone(), &req, Some("")).0), Some(400));
        assert_eq!(
            status(&run(reads.clone(), &req, Some("{nope")).0),
            Some(400)
        );
        assert_eq!(
            status(&run(reads.clone(), &req, Some("\"\\u0001\"")).0),
            None
        );
        assert_eq!(
            status(
                &run(
                    json!({"envelope": "<e>${$}</e>"}),
                    &req,
                    Some("\"\\u0001\"")
                )
                .0
            ),
            Some(400)
        );
        // without escaping the value goes as it is
        let (out, ctx) = run(
            json!({"envelope": "<e>${$.x}</e>", "escape": false}),
            &req,
            Some(r#"{"x": "<b/>"}"#),
        );
        assert_eq!(status(&out), None);
        assert_eq!(ctx.upstream_body.as_deref(), Some(&b"<e><b/></e>"[..]));
        // an action that would break the header
        let action = json!({"envelope": "<e/>", "soap_action": "${$.a}"});
        for bad in [r#"{"a": "x\"y"}"#, r#"{"a": "x\r\ny"}"#, r#"{"a": "x\\y"}"#] {
            assert_eq!(
                status(&run(action.clone(), &req, Some(bad)).0),
                Some(400),
                "{bad}"
            );
        }
        // over the limit, whether the template reads the body or not
        let big = format!("{{\"id\": \"{}\"}}", "x".repeat(64));
        for conf in [
            json!({"envelope": "<e>${$.id}</e>", "max_body_size": 16}),
            json!({"envelope": "<e/>", "max_body_size": 16}),
        ] {
            assert_eq!(status(&run(conf, &req, Some(&big)).0), Some(413));
        }
    }

    #[test]
    fn the_body_earlier_plugins_left_is_read() {
        let p = RestToSoap::from_conf(&json!({"envelope": "<e>${$.id}</e>", "max_body_size": 16}))
            .unwrap();
        let req = Req::get("/").method("POST");
        let mut ctx = PluginCtx {
            request_body: Some(RequestBody {
                data: bytes::Bytes::from_static(br#"{"id": "client"}"#),
                complete: true,
                declared: None,
            }),
            upstream_body: Some(bytes::Bytes::from_static(br#"{"id": "script"}"#)),
            ..Default::default()
        };
        assert!(matches!(
            p.access(&req.info(), &mut ctx, &Consumers::default()),
            Outcome::Continue
        ));
        assert_eq!(ctx.upstream_body.as_deref(), Some(&b"<e>script</e>"[..]));
        ctx.upstream_body = Some(bytes::Bytes::from(vec![b' '; 17]));
        let out = p.access(&req.info(), &mut ctx, &Consumers::default());
        assert_eq!(status(&out), Some(413));
    }

    #[test]
    fn review155_rejects_invalid_templates_with_unicode_diagnostics() {
        let bad = format!("{{#{}á}}", "x".repeat(77));
        assert!(Template::parse(&bad).is_err());
    }

    #[test]
    fn review155_refuses_a_charset_that_does_not_match_the_wire_bytes() {
        for charset in ["UTF-16", "ISO-8859-1"] {
            let conf = json!({"envelope": "<n>café</n>", "charset": charset});
            assert!(RestToSoap::from_conf(&conf).is_err());
        }
    }
}
