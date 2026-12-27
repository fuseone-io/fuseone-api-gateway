// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Allow/deny plugins: `ip-restriction` (client address), `ua-restriction`
//! (User-Agent regexes), `referer-restriction` (Referer host) and
//! `uri-blocker` (request URI regexes).

use crate::ipmatch::IpMatcher;
use crate::plugins::{
    parse, BuildError, Consumers, Outcome, Phase, Plugin, PluginCtx, Reply, RequestInfo,
};
use regex::Regex;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;

/// Exactly one of the two lists, as the APISIX schemas' `oneOf`.
fn one_of<T>(
    plugin: &str,
    allow: Option<T>,
    deny: Option<T>,
    names: (&str, &str),
) -> Result<(T, bool), BuildError> {
    match (allow, deny) {
        (Some(a), None) => Ok((a, true)),
        (None, Some(d)) => Ok((d, false)),
        _ => Err(crate::plugins::invalid(
            plugin,
            format!("set exactly one of {} and {}", names.0, names.1),
        )),
    }
}

fn non_empty<T>(plugin: &str, list: &Option<Vec<T>>) -> Result<(), BuildError> {
    if list.as_ref().is_some_and(Vec::is_empty) {
        return Err(crate::plugins::invalid(plugin, "lists must not be empty"));
    }
    Ok(())
}

// ---- ip-restriction ----

#[derive(Debug, Deserialize, JsonSchema)]
struct IpConf {
    whitelist: Option<Vec<String>>,
    blacklist: Option<Vec<String>>,
    message: Option<String>,
    response_code: Option<u16>,
}

#[derive(Debug)]
pub struct IpRestriction {
    matcher: IpMatcher,
    allow: bool,
    message: String,
    code: u16,
}

impl IpRestriction {
    /// The configuration's JSON Schema.
    pub(crate) fn schema() -> Value {
        crate::plugins::schema::of::<IpConf>()
    }

    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        const NAME: &str = "ip-restriction";
        let c: IpConf = parse(NAME, conf)?;
        non_empty(NAME, &c.whitelist)?;
        non_empty(NAME, &c.blacklist)?;
        let (list, allow) = one_of(NAME, c.whitelist, c.blacklist, ("whitelist", "blacklist"))?;
        let code = c.response_code.unwrap_or(403);
        if !(403..=404).contains(&code) {
            return Err(crate::plugins::invalid(
                NAME,
                "response_code must be 403 or 404",
            ));
        }
        let message = c
            .message
            .unwrap_or_else(|| "Your IP address is not allowed".into());
        if message.is_empty() || message.len() > 1024 {
            return Err(crate::plugins::invalid(
                NAME,
                "message must be 1 to 1024 characters",
            ));
        }
        Ok(IpRestriction {
            matcher: IpMatcher::new(&list).map_err(|e| crate::plugins::invalid(NAME, e))?,
            allow,
            message,
            code,
        })
    }
}

impl Plugin for IpRestriction {
    fn name(&self) -> &'static str {
        "ip-restriction"
    }
    fn priority(&self) -> i32 {
        3000
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        if self.matcher.matches(ctx.client_ip(req)) == self.allow {
            return Outcome::Continue;
        }
        Outcome::Reply(Reply::message(self.code, &self.message))
    }
}

// ---- ua-restriction ----

#[derive(Debug, Deserialize, JsonSchema)]
struct UaConf {
    #[serde(default)]
    bypass_missing: bool,
    allowlist: Option<Vec<String>>,
    denylist: Option<Vec<String>>,
    message: Option<String>,
}

#[derive(Debug)]
pub struct UaRestriction {
    rules: Vec<Regex>,
    allow: bool,
    bypass_missing: bool,
    message: String,
}

impl UaRestriction {
    /// The configuration's JSON Schema.
    pub(crate) fn schema() -> Value {
        crate::plugins::schema::of::<UaConf>()
    }

    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        const NAME: &str = "ua-restriction";
        let c: UaConf = parse(NAME, conf)?;
        non_empty(NAME, &c.allowlist)?;
        non_empty(NAME, &c.denylist)?;
        let (list, allow) = one_of(NAME, c.allowlist, c.denylist, ("allowlist", "denylist"))?;
        let rules = list
            .iter()
            .map(|r| crate::plugins::regex(NAME, r))
            .collect::<Result<_, _>>()?;
        Ok(UaRestriction {
            rules,
            allow,
            bypass_missing: c.bypass_missing,
            message: c.message.unwrap_or_else(|| "Not allowed".into()),
        })
    }
}

impl Plugin for UaRestriction {
    fn name(&self) -> &'static str {
        "ua-restriction"
    }
    fn priority(&self) -> i32 {
        2999
    }
    fn access(&self, req: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        let agents: Vec<&str> = req
            .headers
            .get_all("user-agent")
            .iter()
            .filter_map(|v| v.to_str().ok())
            .map(str::trim)
            .collect();
        let matches = |ua: &str| self.rules.iter().any(|r| r.is_match(ua));
        let passed = if agents.is_empty() {
            self.bypass_missing
        } else if self.allow {
            agents.iter().any(|ua| matches(ua))
        } else {
            !agents.iter().any(|ua| matches(ua))
        };
        if passed {
            Outcome::Continue
        } else {
            Outcome::Reply(Reply::message(403, &self.message))
        }
    }
}

// ---- referer-restriction ----

#[derive(Debug, Deserialize, JsonSchema)]
struct RefererConf {
    #[serde(default)]
    bypass_missing: bool,
    whitelist: Option<Vec<String>>,
    blacklist: Option<Vec<String>>,
    message: Option<String>,
}

#[derive(Debug)]
pub struct RefererRestriction {
    exact: Vec<String>,
    /// From `*.example.com`: `.example.com`
    suffixes: Vec<String>,
    allow: bool,
    bypass_missing: bool,
    message: String,
}

/// Host of a Referer, as lua-resty-http's parse_uri: `[http[s]:]//host[:port]...`.
fn referer_host(referer: &str) -> Option<&str> {
    static RE: std::sync::OnceLock<Regex> = std::sync::OnceLock::new();
    let re = RE
        .get_or_init(|| Regex::new(r"^(?:https?:)?//([^\[\]:/?]+|\[.+?\])").expect("valid regex"));
    re.captures(referer)
        .and_then(|c| c.get(1))
        .map(|m| m.as_str())
}

impl RefererRestriction {
    /// The configuration's JSON Schema.
    pub(crate) fn schema() -> Value {
        crate::plugins::schema::of::<RefererConf>()
    }

    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        const NAME: &str = "referer-restriction";
        let c: RefererConf = parse(NAME, conf)?;
        non_empty(NAME, &c.whitelist)?;
        non_empty(NAME, &c.blacklist)?;
        let (list, allow) = one_of(NAME, c.whitelist, c.blacklist, ("whitelist", "blacklist"))?;
        let (mut exact, mut suffixes) = (vec![], vec![]);
        for h in list {
            match h.strip_prefix('*') {
                Some(rest) => suffixes.push(rest.to_string()),
                None => exact.push(h),
            }
        }
        Ok(RefererRestriction {
            exact,
            suffixes,
            allow,
            bypass_missing: c.bypass_missing,
            message: c
                .message
                .unwrap_or_else(|| "Your referer host is not allowed".into()),
        })
    }
}

impl Plugin for RefererRestriction {
    fn name(&self) -> &'static str {
        "referer-restriction"
    }
    fn priority(&self) -> i32 {
        2990
    }
    fn access(&self, req: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        let block = match req.header("referer").and_then(referer_host) {
            None => !self.bypass_missing,
            Some(host) => {
                let listed = self.exact.iter().any(|h| h == host)
                    || self.suffixes.iter().any(|s| host.ends_with(s.as_str()));
                listed != self.allow
            }
        };
        if block {
            Outcome::Reply(Reply::message(403, &self.message))
        } else {
            Outcome::Continue
        }
    }
}

// ---- uri-blocker ----

#[derive(Debug, Deserialize, JsonSchema)]
struct UriConf {
    #[schemars(length(min = 1), inner(length(min = 1)))]
    block_rules: Vec<String>,
    rejected_code: Option<u16>,
    rejected_msg: Option<String>,
    #[serde(default)]
    case_insensitive: bool,
}

#[derive(Debug)]
pub struct UriBlocker {
    rules: Regex,
    code: u16,
    message: Option<String>,
}

impl UriBlocker {
    /// The configuration's JSON Schema.
    pub(crate) fn schema() -> Value {
        crate::plugins::schema::of::<UriConf>()
    }

    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        const NAME: &str = "uri-blocker";
        let c: UriConf = parse(NAME, conf)?;
        let code = c.rejected_code.unwrap_or(403);
        if code < 200 {
            return Err(crate::plugins::invalid(
                NAME,
                "rejected_code must be 200 or more",
            ));
        }
        // an empty pattern would match, and so block, every URI
        if c.block_rules.is_empty() {
            return Err(crate::plugins::invalid(
                NAME,
                "block_rules must not be empty",
            ));
        }
        for r in &c.block_rules {
            if r.is_empty() {
                return Err(crate::plugins::invalid(
                    NAME,
                    "block_rules must not hold an empty rule",
                ));
            }
            crate::plugins::regex(NAME, r)?;
        }
        let joined = c.block_rules.join("|");
        let pattern = if c.case_insensitive {
            format!("(?i){joined}")
        } else {
            joined
        };
        Ok(UriBlocker {
            rules: crate::plugins::regex(NAME, &pattern)?,
            code,
            message: c.rejected_msg,
        })
    }
}

impl Plugin for UriBlocker {
    fn name(&self) -> &'static str {
        "uri-blocker"
    }
    fn priority(&self) -> i32 {
        2900
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn access(&self, req: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        let blocked = match req.query {
            Some(q) => self.rules.is_match(&format!("{}?{q}", req.path)),
            None => self.rules.is_match(req.path),
        };
        if !blocked {
            return Outcome::Continue;
        }
        Outcome::Reply(match &self.message {
            Some(m) => Reply::error(self.code, m),
            None => Reply::status_page(self.code),
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn run(p: &dyn Plugin, req: Req) -> Outcome {
        p.access(
            &req.info(),
            &mut PluginCtx::default(),
            &Consumers::default(),
        )
    }

    fn rejected(status: u16, message: &str) -> Outcome {
        Outcome::Reply(Reply::message(status, message))
    }

    #[test]
    fn ip_whitelist_and_blacklist() {
        let p = IpRestriction::from_conf(&json!({"whitelist": ["10.0.0.0/8"]})).unwrap();
        assert_eq!(
            run(&p, Req::get("/").with_ip("10.1.1.1")),
            Outcome::Continue
        );
        assert_eq!(
            run(&p, Req::get("/").with_ip("192.0.2.1")),
            rejected(403, "Your IP address is not allowed")
        );
        let p = IpRestriction::from_conf(
            &json!({"blacklist": ["192.0.2.1"], "message": "go away", "response_code": 404}),
        )
        .unwrap();
        assert_eq!(
            run(&p, Req::get("/").with_ip("192.0.2.1")),
            rejected(404, "go away")
        );
        assert_eq!(
            run(&p, Req::get("/").with_ip("192.0.2.2")),
            Outcome::Continue
        );
    }

    #[test]
    fn ip_restriction_uses_the_real_ip() {
        let p = IpRestriction::from_conf(&json!({"blacklist": ["203.0.113.9"]})).unwrap();
        let mut ctx = PluginCtx {
            client_ip: Some("203.0.113.9".into()),
            ..Default::default()
        };
        let req = Req::get("/").with_ip("10.0.0.1");
        assert!(matches!(
            p.access(&req.info(), &mut ctx, &Consumers::default()),
            Outcome::Reply(_)
        ));
    }

    #[test]
    fn ip_restriction_validation() {
        for bad in [
            json!({}),
            json!({"whitelist": ["10.0.0.1"], "blacklist": ["10.0.0.2"]}),
            json!({"whitelist": []}),
            json!({"whitelist": ["nope"]}),
            json!({"whitelist": ["10.0.0.1"], "response_code": 401}),
        ] {
            assert!(IpRestriction::from_conf(&bad).is_err(), "{bad}");
        }
    }

    #[test]
    fn ua_allowlist_and_denylist() {
        let p = UaRestriction::from_conf(
            &json!({"denylist": ["(Baiduspider)/(\\d+)\\.(\\d+)", "bad-bot"]}),
        )
        .unwrap();
        assert_eq!(
            run(&p, Req::get("/").header("user-agent", "curl/8")),
            Outcome::Continue
        );
        assert_eq!(
            run(&p, Req::get("/").header("user-agent", "Baiduspider/3.0")),
            rejected(403, "Not allowed")
        );
        // any of several User-Agent headers denied
        let two = Req::get("/")
            .header("user-agent", "ok")
            .header("user-agent", "  bad-bot ");
        assert_eq!(run(&p, two), rejected(403, "Not allowed"));
        // missing: rejected unless bypass_missing
        assert_eq!(run(&p, Req::get("/")), rejected(403, "Not allowed"));

        let p = UaRestriction::from_conf(
            &json!({"allowlist": ["^Mozilla/"], "bypass_missing": true, "message": "no"}),
        )
        .unwrap();
        assert_eq!(
            run(&p, Req::get("/").header("user-agent", "Mozilla/5.0")),
            Outcome::Continue
        );
        assert_eq!(
            run(&p, Req::get("/").header("user-agent", "curl/8")),
            rejected(403, "no")
        );
        assert_eq!(run(&p, Req::get("/")), Outcome::Continue);
        let two = Req::get("/")
            .header("user-agent", "curl")
            .header("user-agent", "Mozilla/5.0");
        assert_eq!(run(&p, two), Outcome::Continue);
    }

    #[test]
    fn ua_restriction_validation() {
        assert!(UaRestriction::from_conf(&json!({})).is_err());
        assert!(UaRestriction::from_conf(&json!({"allowlist": ["("]})).is_err());
        assert!(UaRestriction::from_conf(&json!({"allowlist": ["a"], "denylist": ["b"]})).is_err());
    }

    #[test]
    fn referer_hosts() {
        assert_eq!(
            referer_host("https://www.example.com:8443/x?y"),
            Some("www.example.com")
        );
        assert_eq!(referer_host("http://a.test"), Some("a.test"));
        assert_eq!(referer_host("//a.test/p"), Some("a.test"));
        assert_eq!(referer_host("http://[::1]:80/"), Some("[::1]"));
        assert_eq!(referer_host("ftp://a.test/"), None);
        assert_eq!(referer_host("a.test/p"), None);
        assert_eq!(referer_host("http:///p"), None);
    }

    #[test]
    fn referer_whitelist_and_blacklist() {
        let p =
            RefererRestriction::from_conf(&json!({"whitelist": ["example.com", "*.example.org"]}))
                .unwrap();
        let r = |v: &str| Req::get("/").header("referer", v);
        assert_eq!(run(&p, r("https://example.com/a")), Outcome::Continue);
        assert_eq!(run(&p, r("https://api.example.org/")), Outcome::Continue);
        let no = rejected(403, "Your referer host is not allowed");
        assert_eq!(run(&p, r("https://example.org/")), no);
        assert_eq!(run(&p, r("https://evil.com/")), no);
        assert_eq!(run(&p, r("not a url")), no);
        assert_eq!(run(&p, Req::get("/")), no);

        let p = RefererRestriction::from_conf(
            &json!({"blacklist": ["evil.com"], "bypass_missing": true}),
        )
        .unwrap();
        assert_eq!(
            run(&p, r("https://evil.com/")),
            Outcome::Reply(Reply::message(403, "Your referer host is not allowed"))
        );
        assert_eq!(run(&p, r("https://good.com/")), Outcome::Continue);
        assert_eq!(run(&p, Req::get("/")), Outcome::Continue);
        assert_eq!(run(&p, r("garbage")), Outcome::Continue);
    }

    #[test]
    fn uri_blocker() {
        let p = UriBlocker::from_conf(&json!({"block_rules": ["root.exe", "^/admin"]})).unwrap();
        assert_eq!(
            run(&p, Req::get("/x/root.exe")),
            Outcome::Reply(Reply::status_page(403))
        );
        assert_eq!(
            run(&p, Req::get("/admin/x")),
            Outcome::Reply(Reply::status_page(403))
        );
        assert_eq!(
            run(&p, Req::get("/x?f=root.exe")),
            Outcome::Reply(Reply::status_page(403))
        );
        assert_eq!(run(&p, Req::get("/ADMIN")), Outcome::Continue);
        assert_eq!(run(&p, Req::get("/ok")), Outcome::Continue);

        let p = UriBlocker::from_conf(
            &json!({"block_rules": ["^/admin"], "case_insensitive": true,
            "rejected_code": 410, "rejected_msg": "gone"}),
        )
        .unwrap();
        assert_eq!(
            run(&p, Req::get("/ADMIN")),
            Outcome::Reply(Reply::error(410, "gone"))
        );
        assert!(UriBlocker::from_conf(&json!({"block_rules": ["("]})).is_err());
        assert!(UriBlocker::from_conf(&json!({})).is_err());
    }

    #[test]
    fn empty_rules_are_refused_rather_than_blocking_everything() {
        // an empty pattern matches every URI
        for rules in [json!([]), json!([""]), json!(["^/admin", ""])] {
            let err = UriBlocker::from_conf(&json!({ "block_rules": rules }));
            assert!(err.is_err(), "{rules}");
        }
        let p = UriBlocker::from_conf(&json!({"block_rules": ["^/admin"]})).unwrap();
        assert_eq!(run(&p, Req::get("/status")), Outcome::Continue);
    }
}
