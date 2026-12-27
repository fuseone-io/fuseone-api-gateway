// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `fault-injection`: delays and/or aborts a share of requests, optionally
//! only those matching `vars` expressions.

use crate::expr::Expr;
use crate::plugins::{
    parse, BuildError, Consumers, Outcome, Phase, Plugin, PluginCtx, Reply, RequestInfo,
};
use crate::vars::Template;
use rand::Rng;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{Map, Value};
use std::time::Duration;

const NAME: &str = "fault-injection";

#[derive(Debug, Deserialize, JsonSchema)]
struct AbortConf {
    http_status: u16,
    body: Option<String>,
    headers: Option<Map<String, Value>>,
    percentage: Option<u8>,
    vars: Option<Vec<Value>>,
}

#[derive(Debug, Deserialize, JsonSchema)]
struct DelayConf {
    duration: f64,
    percentage: Option<u8>,
    vars: Option<Vec<Value>>,
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Debug, Deserialize, JsonSchema)]
struct Conf {
    abort: Option<AbortConf>,
    delay: Option<DelayConf>,
}

/// Which requests a fault applies to.
#[derive(Debug)]
struct When {
    percentage: Option<u8>,
    /// Any expression holding is enough; an empty list never holds.
    vars: Option<Vec<Expr>>,
}

#[derive(Debug)]
struct Abort {
    status: u16,
    body: Option<Template>,
    headers: Vec<(String, Template)>,
    when: When,
}

#[derive(Debug)]
pub struct FaultInjection {
    abort: Option<Abort>,
    delay: Option<(Duration, When)>,
}

fn when(percentage: Option<u8>, vars: Option<Vec<Value>>) -> Result<When, BuildError> {
    if percentage.is_some_and(|p| p > 100) {
        return Err(crate::plugins::invalid(NAME, "percentage must be 0 to 100"));
    }
    if vars.as_ref().is_some_and(|v| v.len() > 20) {
        return Err(crate::plugins::invalid(NAME, "at most 20 vars expressions"));
    }
    let vars = vars
        .map(|list| {
            list.iter()
                .map(|e| Expr::compile(e).map_err(|err| crate::plugins::invalid(NAME, err)))
                .collect::<Result<Vec<_>, _>>()
        })
        .transpose()?;
    Ok(When { percentage, vars })
}

impl FaultInjection {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.abort.is_none() && c.delay.is_none() {
            return Err(crate::plugins::invalid(NAME, "set abort or delay"));
        }
        let abort = match c.abort {
            Some(a) => {
                if a.http_status < 200 {
                    return Err(crate::plugins::invalid(
                        NAME,
                        "http_status must be 200 or more",
                    ));
                }
                let mut headers = Vec::new();
                for (k, v) in a.headers.unwrap_or_default() {
                    let v = match v {
                        Value::String(s) => s,
                        Value::Number(n) => n.to_string(),
                        _ => {
                            return Err(crate::plugins::invalid(
                                NAME,
                                format!("header {k} must be a string or number"),
                            ))
                        }
                    };
                    headers.push((k, Template::parse(&v)));
                }
                Some(Abort {
                    status: a.http_status,
                    body: a.body.as_deref().map(Template::parse),
                    headers,
                    when: when(a.percentage, a.vars)?,
                })
            }
            None => None,
        };
        let delay = match c.delay {
            Some(d) if d.duration < 0.0 => {
                return Err(crate::plugins::invalid(NAME, "duration must be >= 0"))
            }
            Some(d) => Some((
                Duration::from_secs_f64(d.duration),
                when(d.percentage, d.vars)?,
            )),
            None => None,
        };
        Ok(FaultInjection { abort, delay })
    }
}

impl When {
    fn holds(&self, req: &RequestInfo, ctx: &PluginCtx, rng: &mut impl Rng) -> bool {
        let vars = match &self.vars {
            None => true,
            Some(list) => {
                let lookup = |name: &str| crate::vars::get(name, req, ctx).map(|v| v.into_owned());
                list.iter().any(|e| e.eval(&lookup))
            }
        };
        let sampled = self.percentage.is_none_or(|p| rng.gen_range(1..=100) <= p);
        sampled && vars
    }
}

impl Plugin for FaultInjection {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        11000
    }
    fn phase(&self) -> Phase {
        Phase::Rewrite
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let mut rng = rand::thread_rng();
        if let Some((duration, when)) = &self.delay {
            if when.holds(req, ctx, &mut rng) {
                ctx.delay += *duration;
            }
        }
        let Some(abort) = &self.abort else {
            return Outcome::Continue;
        };
        if !abort.when.holds(req, ctx, &mut rng) {
            return Outcome::Continue;
        }
        let mut reply = match &abort.body {
            Some(body) => Reply {
                status: abort.status,
                headers: vec![("content-type".into(), "text/plain".into())],
                body: body.resolve_req(req, ctx).0,
            },
            None => Reply::status_page(abort.status),
        };
        reply.set_headers(
            abort
                .headers
                .iter()
                .map(|(k, v)| (k.clone(), v.resolve_req(req, ctx).0)),
        );
        Outcome::Reply(reply)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn run(conf: Value, req: Req) -> (Outcome, Duration) {
        let p = FaultInjection::from_conf(&conf).unwrap();
        let mut ctx = PluginCtx::default();
        let out = p.access(&req.info(), &mut ctx, &Consumers::default());
        (out, ctx.delay)
    }

    #[test]
    fn aborts_with_body_and_headers() {
        let (out, _) = run(
            json!({"abort": {"http_status": 418, "body": "no $arg_who", "headers": {"x-f": "$host", "x-n": 1}}}),
            Req::get("/?who=jo"),
        );
        let Outcome::Reply(r) = out else {
            panic!("abort expected")
        };
        assert_eq!(r.status, 418);
        assert_eq!(r.body, "no jo");
        assert!(r
            .headers
            .contains(&("x-f".into(), "api.example.com".into())));
        assert!(r.headers.contains(&("x-n".into(), "1".into())));
    }

    #[test]
    fn abort_without_body() {
        let (out, _) = run(json!({"abort": {"http_status": 503}}), Req::get("/"));
        assert_eq!(out, Outcome::Reply(Reply::status_page(503)));
        let (out, _) = run(
            json!({"abort": {"http_status": 200, "body": ""}}),
            Req::get("/"),
        );
        let Outcome::Reply(r) = out else { panic!() };
        assert_eq!((r.status, r.body.as_str()), (200, ""));
    }

    #[test]
    fn delays() {
        let (out, delay) = run(json!({"delay": {"duration": 1.5}}), Req::get("/"));
        assert_eq!(out, Outcome::Continue);
        assert_eq!(delay, Duration::from_millis(1500));
        // delay and abort both apply
        let (out, delay) = run(
            json!({"delay": {"duration": 1}, "abort": {"http_status": 500}}),
            Req::get("/"),
        );
        assert!(matches!(out, Outcome::Reply(_)));
        assert_eq!(delay, Duration::from_secs(1));
    }

    #[test]
    fn percentage() {
        let (out, _) = run(
            json!({"abort": {"http_status": 500, "percentage": 0}}),
            Req::get("/"),
        );
        assert_eq!(out, Outcome::Continue);
        let (out, _) = run(
            json!({"abort": {"http_status": 500, "percentage": 100}}),
            Req::get("/"),
        );
        assert!(matches!(out, Outcome::Reply(_)));
        let p =
            FaultInjection::from_conf(&json!({"abort": {"http_status": 500, "percentage": 50}}))
                .unwrap();
        let aborted = (0..2000)
            .filter(|_| {
                matches!(
                    p.access(
                        &Req::get("/").info(),
                        &mut PluginCtx::default(),
                        &Consumers::default()
                    ),
                    Outcome::Reply(_)
                )
            })
            .count();
        assert!((800..1200).contains(&aborted), "{aborted}");
    }

    #[test]
    fn vars_select_requests() {
        let conf = json!({"abort": {"http_status": 403, "vars": [
            [["arg_name", "==", "jack"]],
            [["http_x_test", "==", "1"]]
        ]}});
        assert!(matches!(
            run(conf.clone(), Req::get("/?name=jack")).0,
            Outcome::Reply(_)
        ));
        assert!(matches!(
            run(conf.clone(), Req::get("/").header("x-test", "1")).0,
            Outcome::Reply(_)
        ));
        assert_eq!(run(conf, Req::get("/?name=rose")).0, Outcome::Continue);
        // an empty list matches nothing, as in APISIX
        let (out, _) = run(
            json!({"abort": {"http_status": 403, "vars": []}}),
            Req::get("/"),
        );
        assert_eq!(out, Outcome::Continue);
    }

    #[test]
    fn validation() {
        for bad in [
            json!({}),
            json!({"abort": {}}),
            json!({"abort": {"http_status": 100}}),
            json!({"abort": {"http_status": 500, "percentage": 101}}),
            json!({"abort": {"http_status": 500, "vars": [["arg_a", "==", "x"]]}}),
            json!({"delay": {"duration": -1}}),
        ] {
            assert!(FaultInjection::from_conf(&bad).is_err(), "{bad}");
        }
    }

    #[test]
    fn review_fault_content_type() {
        let (out, _) = run(
            json!({"abort":{"http_status":503,"body":"{}","headers":{"Content-Type":"application/json"}}}),
            Req::get("/"),
        );
        let Outcome::Reply(r) = out else {
            panic!("expected abort")
        };
        assert_eq!(
            r.headers
                .iter()
                .filter(|(k, _)| k.eq_ignore_ascii_case("content-type"))
                .count(),
            1
        );
    }
}
