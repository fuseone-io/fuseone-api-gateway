// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `cors`: answers preflight (OPTIONS) requests and adds the CORS headers to
//! every response, as the APISIX plugin. Origins come from `allow_origins`
//! (`*`, `**`, `null` or a comma-separated list) or `allow_origins_by_regex`.
//! `allow_origins_by_metadata` needs plugin metadata, which this gateway does
//! not load yet: routes using it fail closed.

use crate::plugins::{
    parse, BuildError, Consumers, Outcome, Phase, Plugin, PluginCtx, Reply, RequestInfo,
};
use regex::Regex;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;

const NAME: &str = "cors";
const ALL_METHODS: &str = "GET,POST,PUT,DELETE,PATCH,HEAD,OPTIONS,CONNECT,TRACE";

fn star() -> String {
    "*".into()
}
fn five() -> i64 {
    5
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Debug, Deserialize, JsonSchema)]
struct Conf {
    #[serde(default = "star")]
    allow_origins: String,
    #[serde(default = "star")]
    allow_methods: String,
    #[serde(default = "star")]
    allow_headers: String,
    expose_headers: Option<String>,
    #[serde(default = "five")]
    max_age: i64,
    #[serde(default)]
    allow_credential: bool,
    allow_origins_by_regex: Option<Vec<String>>,
    #[schemars(skip)]
    allow_origins_by_metadata: Option<Value>,
    timing_allow_origins: Option<String>,
    timing_allow_origins_by_regex: Option<Vec<String>>,
}

/// How origins are allowed, for Access-Control-Allow-Origin or Timing-Allow-Origin.
#[derive(Debug)]
enum Origins {
    /// `*`, `**`, `null` or a single origin: answered as configured
    /// (`**` echoes the request's origin).
    Fixed(String),
    /// Several origins: the request's origin when listed.
    List(Vec<String>),
    /// The request's origin when a regex finds a match in it.
    Regex(Regex),
}

#[derive(Debug)]
pub struct Cors {
    origins: Origins,
    /// The allowed or timing origins depend on the request's: responses
    /// vary by Origin.
    vary: bool,
    methods: String,
    headers: String,
    expose: Option<String>,
    max_age: String,
    credential: bool,
    timing: Option<Origins>,
}

fn origins_list(plugin: &str, field: &str, v: &str) -> Result<Origins, BuildError> {
    static PATTERN: std::sync::OnceLock<Regex> = std::sync::OnceLock::new();
    let pattern = PATTERN.get_or_init(|| {
        Regex::new(r"^(\*|\*\*|null|\w+://[^,]+(,\w+://[^,]+)*)$").expect("valid regex")
    });
    if !pattern.is_match(v) {
        return Err(crate::plugins::invalid(
            plugin,
            format!("invalid {field}: {v}"),
        ));
    }
    Ok(if v.contains(',') {
        Origins::List(v.split(',').map(str::to_string).collect())
    } else {
        Origins::Fixed(v.to_string())
    })
}

fn origins_regex(rules: &[String]) -> Result<Origins, BuildError> {
    for r in rules {
        crate::plugins::regex(NAME, r)?;
    }
    Ok(Origins::Regex(crate::plugins::regex(
        NAME,
        &rules.join("|"),
    )?))
}

impl Cors {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.allow_origins_by_metadata.is_some() {
            return Err(BuildError::Unsupported(
                "cors allow_origins_by_metadata".into(),
            ));
        }
        if c.allow_credential
            && [&c.allow_origins, &c.allow_methods, &c.allow_headers]
                .into_iter()
                .chain(c.expose_headers.as_ref())
                .chain(c.timing_allow_origins.as_ref())
                .any(|v| v == "*")
        {
            return Err(crate::plugins::invalid(
                NAME,
                "you can not set '*' for other option when 'allow_credential' is true",
            ));
        }
        let origins = match &c.allow_origins_by_regex {
            Some(rules) if rules.is_empty() => {
                return Err(crate::plugins::invalid(
                    NAME,
                    "allow_origins_by_regex must not be empty",
                ))
            }
            Some(rules) => {
                origins_list(NAME, "allow_origins", &c.allow_origins)?;
                origins_regex(rules)?
            }
            None => origins_list(NAME, "allow_origins", &c.allow_origins)?,
        };
        let timing = match (&c.timing_allow_origins_by_regex, &c.timing_allow_origins) {
            (Some(rules), _) => Some(origins_regex(rules)?),
            (None, Some(t)) => Some(origins_list(NAME, "timing_allow_origins", t)?),
            (None, None) => None,
        };
        let vary = varies(&origins) || timing.as_ref().is_some_and(varies);
        Ok(Cors {
            origins,
            vary,
            methods: if c.allow_methods == "**" {
                ALL_METHODS.into()
            } else {
                c.allow_methods
            },
            headers: c.allow_headers,
            expose: c.expose_headers.filter(|e| !e.is_empty()),
            max_age: c.max_age.to_string(),
            credential: c.allow_credential,
            timing,
        })
    }
}

/// Whether the answer for these origins depends on the request's origin:
/// anything but `*`, which is the same for every request.
fn varies(origins: &Origins) -> bool {
    !matches!(origins, Origins::Fixed(f) if f == "*")
}

/// The allowed origin to answer for `origin`, if any.
fn allowed(origins: &Origins, origin: Option<&str>) -> Option<String> {
    let candidate = match origins {
        Origins::Fixed(f) if f == "**" => origin.unwrap_or("*").to_string(),
        Origins::Fixed(f) => f.clone(),
        Origins::List(list) => {
            let o = origin?;
            list.iter().find(|l| *l == o)?.clone()
        }
        Origins::Regex(re) => {
            let o = origin?;
            re.is_match(o).then(|| o.to_string())?
        }
    };
    // APISIX keeps the result only when it is `*` or the request's origin.
    (candidate == "*" || Some(candidate.as_str()) == origin).then_some(candidate)
}

impl Plugin for Cors {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        4000
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let origin = req.header("origin");
        if self.vary {
            ctx.response_vary.push("Origin".into());
        }
        if let Some(allow) = allowed(&self.origins, origin) {
            ctx.cors_allow_origins = true;
            let mut set = |k: &str, v: String| ctx.response_headers.push((k.to_string(), v));
            set("Access-Control-Allow-Origin", allow);
            set("Access-Control-Allow-Methods", self.methods.clone());
            set("Access-Control-Max-Age", self.max_age.clone());
            if let Some(e) = &self.expose {
                set("Access-Control-Expose-Headers", e.clone());
            }
            if self.headers == "**" {
                if let Some(h) = req.header("access-control-request-headers") {
                    set("Access-Control-Allow-Headers", h.to_string());
                }
            } else {
                set("Access-Control-Allow-Headers", self.headers.clone());
            }
            if self.credential {
                set("Access-Control-Allow-Credentials", "true".into());
            }
        }
        if let Some(timing) = self.timing.as_ref().and_then(|t| allowed(t, origin)) {
            ctx.response_headers
                .push(("Timing-Allow-Origin".into(), timing));
        }
        if req.method == "OPTIONS" {
            return Outcome::Reply(Reply {
                status: 200,
                headers: vec![("content-type".into(), "text/plain".into())],
                body: String::new(),
            });
        }
        Outcome::Continue
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    /// Response headers the plugin sets (and appends) for `req`, and its outcome.
    fn run(conf: Value, req: Req) -> (Vec<(String, String)>, Outcome) {
        let p = Cors::from_conf(&conf).unwrap();
        let mut ctx = PluginCtx::default();
        let out = p.access(&req.info(), &mut ctx, &Consumers::default());
        let mut headers = ctx.response_headers;
        headers.extend(ctx.response_add_headers);
        headers.extend(ctx.response_vary.into_iter().map(|v| ("Vary".into(), v)));
        (headers, out)
    }

    fn get<'a>(h: &'a [(String, String)], name: &str) -> Option<&'a str> {
        h.iter()
            .find(|(k, _)| k.eq_ignore_ascii_case(name))
            .map(|(_, v)| v.as_str())
    }

    fn from(origin: &str) -> Req {
        Req::get("/").header("origin", origin)
    }

    #[test]
    fn defaults_allow_everything() {
        let (h, out) = run(json!({}), from("https://a.test"));
        assert_eq!(out, Outcome::Continue);
        assert_eq!(get(&h, "Access-Control-Allow-Origin"), Some("*"));
        assert_eq!(get(&h, "Access-Control-Allow-Methods"), Some("*"));
        assert_eq!(get(&h, "Access-Control-Allow-Headers"), Some("*"));
        assert_eq!(get(&h, "Access-Control-Max-Age"), Some("5"));
        assert_eq!(get(&h, "Access-Control-Expose-Headers"), None);
        assert_eq!(get(&h, "Access-Control-Allow-Credentials"), None);
        assert_eq!(get(&h, "Vary"), None);
        // without an Origin header too
        let (h, _) = run(json!({}), Req::get("/"));
        assert_eq!(get(&h, "Access-Control-Allow-Origin"), Some("*"));
    }

    #[test]
    fn preflight_is_answered_here() {
        let (h, out) = run(json!({}), from("https://a.test").method("OPTIONS"));
        assert_eq!(
            out,
            Outcome::Reply(Reply {
                status: 200,
                // nginx's default_type, as APISIX answers the empty preflight
                headers: vec![("content-type".into(), "text/plain".into())],
                body: String::new()
            })
        );
        assert_eq!(get(&h, "Access-Control-Allow-Origin"), Some("*"));
    }

    #[test]
    fn listed_origins() {
        let conf = json!({"allow_origins": "https://a.test,https://b.test", "allow_methods": "GET,POST",
            "allow_headers": "x-a", "expose_headers": "x-b", "max_age": 60, "allow_credential": true});
        let (h, _) = run(conf.clone(), from("https://b.test"));
        assert_eq!(
            get(&h, "Access-Control-Allow-Origin"),
            Some("https://b.test")
        );
        assert_eq!(get(&h, "Access-Control-Allow-Methods"), Some("GET,POST"));
        assert_eq!(get(&h, "Access-Control-Allow-Headers"), Some("x-a"));
        assert_eq!(get(&h, "Access-Control-Expose-Headers"), Some("x-b"));
        assert_eq!(get(&h, "Access-Control-Max-Age"), Some("60"));
        assert_eq!(get(&h, "Access-Control-Allow-Credentials"), Some("true"));
        assert_eq!(get(&h, "Vary"), Some("Origin"));
        // not listed: only Vary
        let (h, _) = run(conf, from("https://evil.test"));
        assert_eq!(h, vec![("Vary".to_string(), "Origin".to_string())]);
    }

    #[test]
    fn a_single_origin_must_match() {
        let conf = json!({"allow_origins": "https://a.test"});
        let (h, _) = run(conf.clone(), from("https://a.test"));
        assert_eq!(
            get(&h, "Access-Control-Allow-Origin"),
            Some("https://a.test")
        );
        let (h, _) = run(conf, from("https://other.test"));
        assert_eq!(get(&h, "Access-Control-Allow-Origin"), None);
        assert_eq!(get(&h, "Vary"), Some("Origin"));
    }

    #[test]
    fn double_star_echoes() {
        let conf = json!({"allow_origins": "**", "allow_methods": "**", "allow_headers": "**"});
        let req = from("https://a.test").header("access-control-request-headers", "x-y, x-z");
        let (h, _) = run(conf.clone(), req);
        assert_eq!(
            get(&h, "Access-Control-Allow-Origin"),
            Some("https://a.test")
        );
        assert_eq!(get(&h, "Access-Control-Allow-Methods"), Some(ALL_METHODS));
        assert_eq!(get(&h, "Access-Control-Allow-Headers"), Some("x-y, x-z"));
        assert_eq!(get(&h, "Vary"), Some("Origin"));
        // no Origin: *, and no Allow-Headers without a request for them
        let (h, _) = run(conf, Req::get("/"));
        assert_eq!(get(&h, "Access-Control-Allow-Origin"), Some("*"));
        assert_eq!(get(&h, "Access-Control-Allow-Headers"), None);
    }

    #[test]
    fn regex_origins() {
        let conf = json!({"allow_origins_by_regex": [".*\\.example\\.com$"]});
        let (h, _) = run(conf.clone(), from("https://api.example.com"));
        assert_eq!(
            get(&h, "Access-Control-Allow-Origin"),
            Some("https://api.example.com")
        );
        let (h, _) = run(conf.clone(), from("https://example.org"));
        assert_eq!(get(&h, "Access-Control-Allow-Origin"), None);
        // allow_origins (default "*") is ignored with regexes, but the
        // answer depends on the origin
        assert_eq!(get(&h, "Vary"), Some("Origin"));
        let (h, _) = run(conf, Req::get("/"));
        assert_eq!(h, vec![("Vary".to_string(), "Origin".to_string())]);
    }

    #[test]
    fn review_regex_origins_vary() {
        let conf = json!({"allow_origins_by_regex":["^https://blue[.]example$"]});
        let (h, _) = run(conf, from("https://blue.example"));
        assert_eq!(
            get(&h, "Access-Control-Allow-Origin"),
            Some("https://blue.example")
        );
        assert_eq!(get(&h, "Vary"), Some("Origin"));
    }

    #[test]
    fn one_resource_answers_two_origins_apart() {
        let confs = [
            json!({"allow_origins": "https://a.test,https://b.test"}),
            json!({"allow_origins_by_regex": ["^https://[ab][.]test$"]}),
            json!({"allow_origins": "**"}),
        ];
        for conf in confs {
            let p = Cors::from_conf(&conf).unwrap();
            for origin in ["https://a.test", "https://b.test"] {
                let mut ctx = PluginCtx::default();
                p.access(&from(origin).info(), &mut ctx, &Consumers::default());
                let h = &ctx.response_headers;
                assert_eq!(
                    get(h, "Access-Control-Allow-Origin"),
                    Some(origin),
                    "{conf}"
                );
                assert_eq!(ctx.response_vary, ["Origin"], "{conf} {origin}");
                assert!(
                    !ctx.response_add_headers
                        .iter()
                        .any(|(k, _)| k.eq_ignore_ascii_case("vary")),
                    "Vary is merged, not appended: {conf}"
                );
            }
        }
    }

    #[test]
    fn timing_by_origin_varies_too() {
        let conf = json!({"timing_allow_origins": "https://a.test,https://b.test"});
        let (h, _) = run(conf, from("https://a.test"));
        assert_eq!(get(&h, "Access-Control-Allow-Origin"), Some("*"));
        assert_eq!(get(&h, "Vary"), Some("Origin"));
        let conf = json!({"timing_allow_origins_by_regex": ["^https://a[.]test$"]});
        let (h, _) = run(conf, from("https://c.test"));
        assert_eq!(get(&h, "Vary"), Some("Origin"));
        // both fixed to `*`: the same answer for every origin
        let (h, _) = run(json!({"timing_allow_origins": "*"}), from("https://a.test"));
        assert_eq!(get(&h, "Vary"), None);
    }

    #[test]
    fn timing_allow_origin() {
        let conf = json!({"timing_allow_origins": "https://a.test,https://b.test"});
        let (h, _) = run(conf.clone(), from("https://a.test"));
        assert_eq!(get(&h, "Timing-Allow-Origin"), Some("https://a.test"));
        let (h, _) = run(conf, from("https://c.test"));
        assert_eq!(get(&h, "Timing-Allow-Origin"), None);
        let (h, _) = run(
            json!({"timing_allow_origins_by_regex": ["a\\.test"]}),
            from("https://a.test"),
        );
        assert_eq!(get(&h, "Timing-Allow-Origin"), Some("https://a.test"));
    }

    #[test]
    fn validation() {
        for bad in [
            json!({"allow_credential": true}),
            json!({"allow_credential": true, "allow_origins": "https://a.test", "allow_methods": "GET", "allow_headers": "x", "expose_headers": "*"}),
            json!({"allow_origins": "a.test"}),
            json!({"allow_origins": "https://a.test, https://b.test"}),
            json!({"allow_origins_by_regex": ["("]}),
            json!({"timing_allow_origins": "nope"}),
        ] {
            assert!(Cors::from_conf(&bad).is_err(), "{bad}");
        }
        assert_eq!(
            Cors::from_conf(&json!({"allow_origins_by_metadata": ["k"]})).err(),
            Some(BuildError::Unsupported(
                "cors allow_origins_by_metadata".into()
            ))
        );
        assert!(Cors::from_conf(&json!({"allow_origins": "null"})).is_ok());
    }
}
