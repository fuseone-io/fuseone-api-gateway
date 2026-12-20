//! `redirect`: answers with a redirect: to a `uri` template (`$host`,
//! `${request_uri}`...), to `regex_uri` applied to the path, or from HTTP to
//! HTTPS.

use crate::ipmatch::IpMatcher;
use crate::plugins::{
    parse, BuildError, Consumers, Outcome, Phase, Plugin, PluginCtx, Reply, RequestInfo,
};
use regex::Regex;
use serde::Deserialize;
use serde_json::Value;
use std::sync::OnceLock;

const NAME: &str = "redirect";

/// Peers whose X-Forwarded-Proto is believed (`--trusted-addresses`, as
/// APISIX's `apisix.trusted_addresses`). Unset: nobody's.
pub static TRUSTED_ADDRESSES: OnceLock<IpMatcher> = OnceLock::new();

/// The request's scheme: X-Forwarded-Proto from a trusted peer, else the
/// connection's.
fn scheme(req: &RequestInfo, ctx: &PluginCtx, trusted: Option<&IpMatcher>) -> String {
    let forwarded = trusted
        .filter(|t| t.matches(ctx.client_ip(req)))
        .and_then(|_| req.header("x-forwarded-proto"));
    match forwarded {
        Some(p) => p.to_ascii_lowercase(),
        None => (if req.https { "https" } else { "http" }).to_string(),
    }
}

/// Port of the HTTPS listener, for `http_to_https`. Unset (or 443) means
/// the redirect carries no port.
pub static HTTPS_PORT: OnceLock<u16> = OnceLock::new();

fn code_302() -> u16 {
    302
}

#[derive(Debug, Deserialize)]
struct Conf {
    #[serde(default = "code_302")]
    ret_code: u16,
    uri: Option<String>,
    regex_uri: Option<Vec<String>>,
    http_to_https: Option<bool>,
    #[serde(default)]
    encode_uri: bool,
    #[serde(default)]
    append_query_string: bool,
}

/// A piece of a redirect `uri`: literal text or a variable. Unlike other
/// templates, names are `[0-9a-zA-Z_]` only and `\$name` stays as written.
#[derive(Debug, Clone, PartialEq)]
enum Seg {
    Lit(String),
    Var(String),
}

fn parse_uri_template(tpl: &str) -> Vec<Seg> {
    let is_name = |c: char| c.is_ascii_alphanumeric() || c == '_';
    let name_len = |s: &str| s.len() - s.trim_start_matches(is_name).len();
    let mut segs = Vec::new();
    let mut lit = String::new();
    let mut rest = tpl;
    while let Some(i) = rest.find('$') {
        let escaped = rest[..i].ends_with('\\');
        lit.push_str(&rest[..i]);
        let after = &rest[i + 1..];
        let braced = after
            .strip_prefix('{')
            .map(|b| (b, name_len(b)))
            .filter(|(b, n)| *n > 0 && b[*n..].starts_with('}'));
        let plain = name_len(after);
        if escaped {
            // `\$name` stays as written, backslash included
            lit.push('$');
            lit.push_str(&after[..plain]);
            rest = &after[plain..];
            continue;
        }
        let (name, used) = match braced {
            Some((b, n)) => (&b[..n], n + 2),
            None if plain > 0 => (&after[..plain], plain),
            None => {
                lit.push('$');
                rest = after;
                continue;
            }
        };
        if !lit.is_empty() {
            segs.push(Seg::Lit(std::mem::take(&mut lit)));
        }
        segs.push(Seg::Var(name.to_string()));
        rest = &after[used..];
    }
    lit.push_str(rest);
    if !lit.is_empty() {
        segs.push(Seg::Lit(lit));
    }
    segs
}

fn expand(segs: &[Seg], req: &RequestInfo, ctx: &PluginCtx) -> String {
    let mut out = String::new();
    for seg in segs {
        match seg {
            Seg::Lit(s) => out.push_str(s),
            Seg::Var(name) => {
                if let Some(v) = crate::vars::get(name, req, ctx) {
                    out.push_str(&v);
                }
            }
        }
    }
    out
}

#[derive(Debug)]
enum Target {
    Uri(Vec<Seg>),
    Regex(Regex, String),
    None,
}

#[derive(Debug)]
pub struct Redirect {
    ret_code: u16,
    target: Target,
    http_to_https: bool,
    encode_uri: bool,
    append_query_string: bool,
}

impl Redirect {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let set = [
            c.uri.is_some(),
            c.regex_uri.is_some(),
            c.http_to_https.is_some(),
        ];
        if set.iter().filter(|s| **s).count() != 1 {
            return Err(crate::plugins::invalid(
                NAME,
                "set exactly one of uri, regex_uri and http_to_https",
            ));
        }
        if c.ret_code < 200 {
            return Err(crate::plugins::invalid(
                NAME,
                "ret_code must be 200 or more",
            ));
        }
        let http_to_https = c.http_to_https.unwrap_or(false);
        if http_to_https && c.append_query_string {
            return Err(crate::plugins::invalid(
                NAME,
                "only one of `http_to_https` and `append_query_string` can be configured.",
            ));
        }
        let target = match (c.uri, c.regex_uri) {
            (Some(u), _) if u.len() < 2 => {
                return Err(crate::plugins::invalid(NAME, "uri is too short"))
            }
            (Some(u), _) => Target::Uri(parse_uri_template(&u)),
            (None, Some(r)) if r.len() == 2 => {
                Target::Regex(crate::plugins::regex(NAME, &r[0])?, r[1].clone())
            }
            (None, Some(_)) => {
                return Err(crate::plugins::invalid(
                    NAME,
                    "regex_uri must be [pattern, replacement]",
                ))
            }
            (None, None) => Target::None,
        };
        Ok(Redirect {
            ret_code: c.ret_code,
            target,
            http_to_https,
            encode_uri: c.encode_uri,
            append_query_string: c.append_query_string,
        })
    }
}

/// nginx's `ngx_escape_uri` (NGX_ESCAPE_URI): control characters, space,
/// `#`, `%`, `?`, DEL and non-ASCII bytes.
fn escape_uri(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for &b in s.as_bytes() {
        if !(0x20..0x7f).contains(&b) || matches!(b, b' ' | b'#' | b'%' | b'?') {
            out.push_str(&format!("%{b:02X}"));
        } else {
            out.push(b as char);
        }
    }
    out
}

impl Plugin for Redirect {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        900
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let scheme = scheme(req, ctx, TRUSTED_ADDRESSES.get());
        let mut code = self.ret_code;
        let uri = if self.http_to_https && scheme != "https" {
            let template = match HTTPS_PORT.get() {
                None | Some(443) => "https://$host$request_uri".to_string(),
                Some(port) => format!("https://$host:{port}$request_uri"),
            };
            code = if matches!(req.method, "GET" | "HEAD") {
                301
            } else {
                308
            };
            expand(&parse_uri_template(&template), req, ctx)
        } else {
            match &self.target {
                Target::Uri(segs) => expand(segs, req, ctx),
                Target::Regex(re, rep) => match crate::plugins::ngx_sub(re, req.path, rep) {
                    Some(uri) => uri,
                    None => return Outcome::Continue,
                },
                Target::None => return Outcome::Continue,
            }
        };
        let query_at = uri.find('?');
        let mut uri = match (self.encode_uri, query_at) {
            (false, _) => uri,
            (true, Some(i)) => format!("{}{}", escape_uri(&uri[..i]), &uri[i..]),
            (true, None) => escape_uri(&uri),
        };
        if self.append_query_string {
            if let Some(q) = req.query {
                uri.push(if query_at.is_some() { '&' } else { '?' });
                uri.push_str(q);
            }
        }
        Outcome::Reply(Reply::status_page(code).with_header("Location", uri))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn run(conf: Value, req: Req) -> Option<(u16, String)> {
        let p = Redirect::from_conf(&conf).unwrap();
        match p.access(
            &req.info(),
            &mut PluginCtx::default(),
            &Consumers::default(),
        ) {
            Outcome::Continue => None,
            Outcome::Reply(r) => {
                let loc = r
                    .headers
                    .iter()
                    .find(|(k, _)| k == "Location")
                    .map(|(_, v)| v.clone());
                assert_eq!(r.body, Reply::status_page(r.status).body);
                Some((r.status, loc.expect("Location")))
            }
        }
    }

    #[test]
    fn uri_templates() {
        let to = |uri: &str, req: Req| run(json!({"uri": uri}), req);
        assert_eq!(to("/new", Req::get("/old")), Some((302, "/new".into())));
        assert_eq!(
            to("https://$host${request_uri}", Req::get("/a?b=1")),
            Some((302, "https://api.example.com/a?b=1".into()))
        );
        // names stop at a dot; \\$ is kept; a lone $ is text; unknown vars vanish
        assert_eq!(
            to("//$host.cdn/x", Req::get("/")),
            Some((302, "//api.example.com.cdn/x".into()))
        );
        assert_eq!(
            to("/a\\$host", Req::get("/")),
            Some((302, "/a\\$host".into()))
        );
        assert_eq!(to("/cost$", Req::get("/")), Some((302, "/cost$".into())));
        assert_eq!(to("/x$nope/y", Req::get("/")), Some((302, "/x/y".into())));
        assert_eq!(
            run(json!({"uri": "/n", "ret_code": 301}), Req::get("/")),
            Some((301, "/n".into()))
        );
    }

    #[test]
    fn regex_uri() {
        let conf = json!({"regex_uri": ["^/old/(.*)", "/new/$1"], "ret_code": 307});
        assert_eq!(
            run(conf.clone(), Req::get("/old/a/b?q=1")),
            Some((307, "/new/a/b".into()))
        );
        assert_eq!(run(conf, Req::get("/other")), None);
    }

    #[test]
    fn query_string_and_encoding() {
        let conf = json!({"uri": "/new", "append_query_string": true});
        assert_eq!(
            run(conf.clone(), Req::get("/old?a=1")),
            Some((302, "/new?a=1".into()))
        );
        assert_eq!(run(conf, Req::get("/old")), Some((302, "/new".into())));
        let conf = json!({"uri": "/new?x=1", "append_query_string": true});
        assert_eq!(
            run(conf, Req::get("/old?a=1")),
            Some((302, "/new?x=1&a=1".into()))
        );
        let conf = json!({"uri": "/a b/ç#?x y", "encode_uri": true});
        assert_eq!(
            run(conf, Req::get("/")),
            Some((302, "/a%20b/%C3%A7%23?x y".into()))
        );
    }

    #[test]
    fn http_to_https() {
        let conf = json!({"http_to_https": true});
        // HTTPS_PORT is unset in tests: no port
        assert_eq!(
            run(conf.clone(), Req::get("/a?b=1")),
            Some((301, "https://api.example.com/a?b=1".into()))
        );
        assert_eq!(
            run(conf.clone(), Req::get("/a").method("POST")),
            Some((308, "https://api.example.com/a".into()))
        );
        let mut tls = Req::get("/a");
        tls.https = true;
        assert_eq!(run(conf.clone(), tls), None);
        // a client cannot claim HTTPS: X-Forwarded-Proto counts from trusted proxies only
        assert_eq!(
            run(
                conf.clone(),
                Req::get("/a").header("x-forwarded-proto", "https")
            ),
            Some((301, "https://api.example.com/a".into()))
        );
        assert_eq!(run(json!({"http_to_https": false}), Req::get("/a")), None);
    }

    #[test]
    fn forwarded_proto_from_trusted_proxies() {
        let trusted = IpMatcher::new(&["10.0.0.0/8"]).unwrap();
        let behind = Req::get("/")
            .with_ip("10.0.0.2")
            .header("x-forwarded-proto", "HTTPS");
        assert_eq!(
            scheme(&behind.info(), &PluginCtx::default(), Some(&trusted)),
            "https"
        );
        let direct = Req::get("/")
            .with_ip("192.0.2.1")
            .header("x-forwarded-proto", "https");
        assert_eq!(
            scheme(&direct.info(), &PluginCtx::default(), Some(&trusted)),
            "http"
        );
        assert_eq!(scheme(&behind.info(), &PluginCtx::default(), None), "http");
    }

    #[test]
    fn escapes_like_nginx() {
        assert_eq!(escape_uri("/a b#c%d?e"), "/a%20b%23c%25d%3Fe");
        assert_eq!(
            escape_uri("/ok-._~!$&'()*+,;=:@[]"),
            "/ok-._~!$&'()*+,;=:@[]"
        );
        assert_eq!(escape_uri("\u{7f}\n"), "%7F%0A");
    }

    #[test]
    fn validation() {
        for bad in [
            json!({}),
            json!({"uri": "/a", "http_to_https": true}),
            json!({"uri": "/"}),
            json!({"regex_uri": ["("]}),
            json!({"regex_uri": ["(", "/x"]}),
            json!({"http_to_https": true, "append_query_string": true}),
            json!({"uri": "/a", "ret_code": 100}),
        ] {
            assert!(Redirect::from_conf(&bad).is_err(), "{bad}");
        }
    }
}
