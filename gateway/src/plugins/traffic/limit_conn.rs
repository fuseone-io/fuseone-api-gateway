// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `limit-conn`: concurrent requests per key (local policy), as
//! resty.limit.conn. Up to `conn` run at once; the next `burst` wait
//! `default_conn_delay` per `conn` already running; the rest are rejected.
//! A request's count is released when the request ends.

use crate::plugins::limit_req::{shard_of, LimitKey};
use crate::plugins::{
    parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use crate::vars::Template;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::collections::HashMap;
use std::sync::{Arc, Mutex};
use std::time::Duration;

const NAME: &str = "limit-conn";
const SHARDS: usize = 16;

fn var() -> String {
    "var".into()
}
fn local() -> String {
    "local".into()
}
fn code_503() -> u16 {
    503
}

#[derive(Debug, Deserialize, JsonSchema)]
struct RuleConf {
    #[schemars(with = "crate::plugins::schema::IntegerOrString")]
    conn: Value,
    #[schemars(with = "crate::plugins::schema::IntegerOrString")]
    burst: Value,
    key: String,
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Debug, Deserialize, JsonSchema)]
struct Conf {
    #[schemars(with = "Option<crate::plugins::schema::IntegerOrString>")]
    conn: Option<Value>,
    #[schemars(with = "Option<crate::plugins::schema::IntegerOrString>")]
    burst: Option<Value>,
    default_conn_delay: f64,
    key: Option<String>,
    #[serde(default = "var")]
    #[schemars(extend("enum" = ["var", "var_combination"]))]
    key_type: String,
    #[serde(default = "local")]
    #[schemars(extend("enum" = ["local"]))]
    policy: String,
    #[serde(default = "code_503")]
    #[schemars(range(min = 200, max = 599))]
    rejected_code: u16,
    rejected_msg: Option<String>,
    #[serde(default)]
    allow_degradation: bool,
    rules: Option<Vec<RuleConf>>,
}

/// `conn` or `burst`: a number, or a template resolved per request.
#[derive(Debug, Clone)]
enum Amount {
    Fixed(i64),
    Template(Template),
}

impl Amount {
    fn parse(v: &Value, allow_zero: bool) -> Result<Self, BuildError> {
        match v {
            Value::String(s) => Ok(Amount::Template(Template::parse(s))),
            Value::Number(n) => match n.as_i64() {
                Some(n) if n > 0 || (allow_zero && n == 0) => Ok(Amount::Fixed(n)),
                _ => Err(crate::plugins::invalid(
                    NAME,
                    format!("conn and burst must be integers > 0 (burst >= 0), got {n}"),
                )),
            },
            other => Err(crate::plugins::invalid(
                NAME,
                format!("conn and burst must be integers or strings, got {other}"),
            )),
        }
    }

    /// The value for this request; `None` when it does not resolve to a
    /// suitable integer.
    fn resolve(&self, allow_zero: bool, req: &RequestInfo, ctx: &PluginCtx) -> Option<i64> {
        let t = match self {
            Amount::Fixed(n) => return Some(*n),
            Amount::Template(t) => t,
        };
        let v: f64 = t.resolve_req(req, ctx).0.trim().parse().ok()?;
        let ok = v.fract() == 0.0
            && v <= 9_007_199_254_740_991.0
            && (v > 0.0 || (allow_zero && v == 0.0));
        ok.then_some(v as i64)
    }
}

#[derive(Debug, Clone)]
enum RuleKey {
    Single(LimitKey),
    /// A rule's key template; the rule is skipped when nothing resolves.
    Template(Template),
}

#[derive(Debug, Clone)]
struct Rule {
    conn: Amount,
    burst: Amount,
    key: RuleKey,
}

type Counts = Vec<Mutex<HashMap<String, i64>>>;

fn new_counts() -> Counts {
    (0..SHARDS).map(|_| Mutex::new(HashMap::new())).collect()
}

/// Holds one count until the request ends.
struct Held {
    counts: Arc<Counts>,
    key: String,
}

impl Drop for Held {
    fn drop(&mut self) {
        let shard = &self.counts[shard_of(&self.key, SHARDS)];
        let mut map = shard.lock().unwrap_or_else(|p| p.into_inner());
        if let Some(c) = map.get_mut(&self.key) {
            *c -= 1;
            if *c <= 0 {
                map.remove(&self.key);
            }
        }
    }
}

pub struct LimitConn {
    rules: Vec<Rule>,
    /// The single-rule form: resolution errors answer 500 rather than skip.
    single: bool,
    unit_delay: Duration,
    rejected_code: u16,
    rejected_msg: Option<String>,
    allow_degradation: bool,
    counts: Arc<Counts>,
}

impl LimitConn {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.policy != "local" {
            return Err(BuildError::Unsupported(format!(
                "limit-conn policy {}",
                c.policy
            )));
        }
        if c.default_conn_delay <= 0.0 {
            return Err(crate::plugins::invalid(
                NAME,
                "default_conn_delay must be > 0",
            ));
        }
        if !(200..=599).contains(&c.rejected_code) {
            return Err(crate::plugins::invalid(
                NAME,
                "rejected_code must be 200 to 599",
            ));
        }
        let single = (c.conn.as_ref(), c.burst.as_ref(), c.key.as_ref());
        let (rules, is_single) = match (single, c.rules) {
            ((Some(conn), Some(burst), Some(key)), None) => (
                vec![Rule {
                    conn: Amount::parse(conn, false)?,
                    burst: Amount::parse(burst, true)?,
                    key: RuleKey::Single(LimitKey::parse(NAME, &c.key_type, key)?),
                }],
                true,
            ),
            ((None, None, None), Some(rules)) => (
                rules
                    .iter()
                    .map(|r| {
                        Ok(Rule {
                            conn: Amount::parse(&r.conn, false)?,
                            burst: Amount::parse(&r.burst, true)?,
                            key: RuleKey::Template(Template::parse(&r.key)),
                        })
                    })
                    .collect::<Result<_, BuildError>>()?,
                false,
            ),
            _ => {
                return Err(crate::plugins::invalid(
                    NAME,
                    "set either conn, burst and key, or rules",
                ))
            }
        };
        Ok(LimitConn {
            rules,
            single: is_single,
            unit_delay: Duration::from_secs_f64(c.default_conn_delay),
            rejected_code: c.rejected_code,
            rejected_msg: c.rejected_msg,
            allow_degradation: c.allow_degradation,
            counts: Arc::new(new_counts()),
        })
    }

    /// Uses the counts stored under `key` (see [`crate::plugins::state`]).
    pub fn shared(mut self, key: &str) -> Self {
        self.counts = crate::plugins::state::shared(key, new_counts);
        self
    }

    /// Takes one count for `key`: the hold and the delay, or `None` when
    /// over `max + burst`.
    fn incoming(&self, key: &str, max: i64, burst: i64) -> Option<(Held, Duration)> {
        let shard = &self.counts[shard_of(key, SHARDS)];
        let mut map = shard.lock().unwrap_or_else(|p| p.into_inner());
        let count = map.entry(key.to_string()).or_insert(0);
        *count += 1;
        let n = *count;
        if n > max + burst {
            *count -= 1;
            if *count <= 0 {
                map.remove(key);
            }
            return None;
        }
        let delay = if n > max {
            self.unit_delay * ((n - 1) / max) as u32
        } else {
            Duration::ZERO
        };
        let held = Held {
            counts: self.counts.clone(),
            key: key.to_string(),
        };
        Some((held, delay))
    }

    fn unavailable(&self) -> Outcome {
        if self.allow_degradation {
            Outcome::Continue
        } else {
            Outcome::Reply(Reply::status_page(500))
        }
    }

    fn reject(&self) -> Outcome {
        Outcome::Reply(match &self.rejected_msg {
            Some(m) => Reply::error(self.rejected_code, m),
            None => Reply::status_page(self.rejected_code),
        })
    }
}

impl Plugin for LimitConn {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        1003
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let mut resolved = Vec::with_capacity(self.rules.len());
        for rule in &self.rules {
            let conn = rule.conn.resolve(false, req, ctx);
            let burst = rule.burst.resolve(true, req, ctx);
            let key = match &rule.key {
                RuleKey::Single(k) => Some(k.resolve(req, ctx)),
                RuleKey::Template(t) => {
                    let (key, n) = t.resolve_req(req, ctx);
                    (n > 0).then_some(key)
                }
            };
            match (conn, burst, key) {
                (Some(c), Some(b), Some(k)) => resolved.push((c, b, k)),
                _ if self.single => return self.unavailable(),
                _ => {}
            }
        }
        if resolved.is_empty() {
            return self.unavailable();
        }
        for (conn, burst, key) in resolved {
            match self.incoming(&key, conn, burst) {
                Some((held, delay)) => {
                    ctx.guards.push(Box::new(held));
                    if delay >= Duration::from_millis(1) {
                        ctx.delay += delay;
                    }
                }
                None => return self.reject(),
            }
        }
        Outcome::Continue
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn plugin(conf: Value) -> LimitConn {
        LimitConn::from_conf(&conf).unwrap()
    }

    fn run(p: &LimitConn, req: &Req) -> (Outcome, PluginCtx) {
        let mut ctx = PluginCtx::default();
        let out = p.access(&req.info(), &mut ctx, &Consumers::default());
        (out, ctx)
    }

    #[test]
    fn counts_concurrent_requests_and_releases_them() {
        let p =
            plugin(json!({"conn": 1, "burst": 1, "default_conn_delay": 0.1, "key": "remote_addr"}));
        let req = Req::get("/");
        let (out, first) = run(&p, &req);
        assert_eq!(out, Outcome::Continue);
        assert_eq!(first.delay, Duration::ZERO);
        // over conn, within burst: waits one unit
        let (out, second) = run(&p, &req);
        assert_eq!(out, Outcome::Continue);
        assert_eq!(second.delay, Duration::from_millis(100));
        // over conn + burst
        let (out, third) = run(&p, &req);
        assert_eq!(out, Outcome::Reply(Reply::status_page(503)));
        drop(third);
        let (out, _) = run(&p, &req);
        assert!(matches!(out, Outcome::Reply(_)));
        // requests end: counts are released
        drop(first);
        drop(second);
        let (out, ctx) = run(&p, &req);
        assert_eq!(out, Outcome::Continue);
        assert_eq!(ctx.delay, Duration::ZERO);
        drop(ctx);
        assert_eq!(
            p.counts
                .iter()
                .map(|s| s.lock().unwrap().len())
                .sum::<usize>(),
            0
        );
    }

    #[test]
    fn delay_grows_per_conn_running() {
        let p =
            plugin(json!({"conn": 2, "burst": 4, "default_conn_delay": 0.5, "key": "remote_addr"}));
        let req = Req::get("/");
        let held: Vec<_> = (0..6).map(|_| run(&p, &req)).collect();
        let delays: Vec<u64> = held
            .iter()
            .map(|(_, c)| c.delay.as_millis() as u64)
            .collect();
        // floor((n - 1) / conn) units for the n-th request over conn
        assert_eq!(delays, [0, 0, 500, 500, 1000, 1000]);
    }

    #[test]
    fn rejection_message_and_keys() {
        let p = plugin(
            json!({"conn": 1, "burst": 0, "default_conn_delay": 1, "key": "http_x_user",
            "rejected_code": 429, "rejected_msg": "busy"}),
        );
        let a = Req::get("/").header("x-user", "a");
        let (_, held) = run(&p, &a);
        assert_eq!(run(&p, &a).0, Outcome::Reply(Reply::error(429, "busy")));
        assert_eq!(
            run(&p, &Req::get("/").header("x-user", "b")).0,
            Outcome::Continue
        );
        drop(held);
    }

    #[test]
    fn rules_with_templates() {
        let p = plugin(json!({"default_conn_delay": 1, "rules": [
            {"conn": "$http_x_conn", "burst": 0, "key": "user:$http_x_user"},
            {"conn": 5, "burst": 0, "key": "$http_x_absent"}
        ]}));
        let req = Req::get("/").header("x-user", "u").header("x-conn", "2");
        let (o1, h1) = run(&p, &req);
        let (o2, h2) = run(&p, &req);
        assert_eq!((o1, o2), (Outcome::Continue, Outcome::Continue));
        assert!(matches!(run(&p, &req).0, Outcome::Reply(_)));
        // a rule whose conn does not resolve is skipped; none left is a 500
        let (out, _) = run(&p, &Req::get("/").header("x-user", "v"));
        assert_eq!(out, Outcome::Reply(Reply::status_page(500)));
        drop((h1, h2));
    }

    #[test]
    fn single_form_template_errors() {
        let p = plugin(
            json!({"conn": "$http_x_conn", "burst": 0, "default_conn_delay": 1, "key": "remote_addr"}),
        );
        assert_eq!(
            run(&p, &Req::get("/").header("x-conn", "0")).0,
            Outcome::Reply(Reply::status_page(500))
        );
        assert_eq!(
            run(&p, &Req::get("/").header("x-conn", "1.5")).0,
            Outcome::Reply(Reply::status_page(500))
        );
        assert_eq!(
            run(&p, &Req::get("/").header("x-conn", "x")).0,
            Outcome::Reply(Reply::status_page(500))
        );
        assert_eq!(
            run(&p, &Req::get("/").header("x-conn", "3")).0,
            Outcome::Continue
        );
        let lenient = plugin(
            json!({"conn": "$http_x_conn", "burst": 0, "default_conn_delay": 1,
            "key": "remote_addr", "allow_degradation": true}),
        );
        assert_eq!(run(&lenient, &Req::get("/")).0, Outcome::Continue);
    }

    #[test]
    fn validation() {
        for bad in [
            json!({"conn": 1, "burst": 0, "key": "remote_addr"}),
            json!({"conn": 0, "burst": 0, "default_conn_delay": 1, "key": "remote_addr"}),
            json!({"conn": 1, "burst": -1, "default_conn_delay": 1, "key": "remote_addr"}),
            json!({"conn": 1.5, "burst": 0, "default_conn_delay": 1, "key": "remote_addr"}),
            json!({"conn": 1, "burst": 0, "default_conn_delay": 0, "key": "remote_addr"}),
            json!({"conn": 1, "burst": 0, "default_conn_delay": 1}),
            json!({"conn": 1, "burst": 0, "default_conn_delay": 1, "key": "k", "rules": []}),
        ] {
            assert!(LimitConn::from_conf(&bad).is_err(), "{bad}");
        }
        assert_eq!(
            LimitConn::from_conf(&json!({"conn": 1, "burst": 0, "default_conn_delay": 1, "key": "k", "policy": "redis"})).err(),
            Some(BuildError::Unsupported("limit-conn policy redis".into()))
        );
    }
}
