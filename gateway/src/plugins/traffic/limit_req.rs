// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `limit-req`: leaky bucket per key (local policy), as resty.limit.req.
//! Requests over `rate` per second wait (up to `burst` of them) unless
//! `nodelay`; beyond the burst they are rejected.

use crate::plugins::{
    parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use crate::vars::Template;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::collections::HashMap;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

const NAME: &str = "limit-req";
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

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Debug, Deserialize, JsonSchema)]
struct Conf {
    rate: f64,
    burst: f64,
    key: String,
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
    nodelay: bool,
}

/// How a limit plugin finds the key of a request.
#[derive(Debug, Clone)]
pub enum LimitKey {
    /// A variable name (`remote_addr`, `http_x_api_key`, `consumer_name`...).
    Var(String),
    /// A template such as `$remote_addr $http_x_user`; no variable resolved
    /// means no key.
    Combination(Template),
}

impl LimitKey {
    pub fn parse(plugin: &str, key_type: &str, key: &str) -> Result<Self, BuildError> {
        match key_type {
            "var" => Ok(LimitKey::Var(key.to_string())),
            "var_combination" => Ok(LimitKey::Combination(Template::parse(key))),
            other => Err(crate::plugins::invalid(
                plugin,
                format!("unknown key_type {other}"),
            )),
        }
    }

    /// The key for `req`, falling back to the client address (as APISIX).
    pub fn resolve(&self, req: &RequestInfo, ctx: &PluginCtx) -> String {
        let value = match self {
            LimitKey::Var(name) => crate::vars::get(name, req, ctx).map(|v| v.into_owned()),
            LimitKey::Combination(t) => {
                let (key, resolved) = t.resolve_req(req, ctx);
                (resolved > 0).then_some(key)
            }
        };
        value.unwrap_or_else(|| ctx.client_ip(req).to_string())
    }
}

#[derive(Debug, Clone, Copy)]
struct Bucket {
    /// Requests over the rate, in thousandths.
    excess: f64,
    last: Instant,
}

struct Buckets {
    shards: Vec<Mutex<HashMap<String, Bucket>>>,
    last_sweep: Mutex<Option<Instant>>,
}

fn new_buckets() -> Buckets {
    Buckets {
        shards: (0..SHARDS).map(|_| Mutex::new(HashMap::new())).collect(),
        last_sweep: Mutex::new(None),
    }
}

pub(crate) fn shard_of(key: &str, n: usize) -> usize {
    // FNV-1a, enough to spread keys over the shards
    let mut h: u64 = 0xcbf29ce484222325;
    for b in key.bytes() {
        h ^= b as u64;
        h = h.wrapping_mul(0x100000001b3);
    }
    (h as usize) % n
}

pub struct LimitReq {
    /// Requests per second, in thousandths.
    rate: f64,
    /// In thousandths.
    burst: f64,
    key: LimitKey,
    rejected_code: u16,
    rejected_msg: Option<String>,
    nodelay: bool,
    buckets: Arc<Buckets>,
}

impl LimitReq {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.rate <= 0.0 || c.burst < 0.0 {
            return Err(crate::plugins::invalid(
                NAME,
                "rate must be > 0 and burst >= 0",
            ));
        }
        if c.policy != "local" {
            return Err(BuildError::Unsupported(format!(
                "limit-req policy {}",
                c.policy
            )));
        }
        if !(200..=599).contains(&c.rejected_code) {
            return Err(crate::plugins::invalid(
                NAME,
                "rejected_code must be 200 to 599",
            ));
        }
        Ok(LimitReq {
            rate: c.rate * 1000.0,
            burst: c.burst * 1000.0,
            key: LimitKey::parse(NAME, &c.key_type, &c.key)?,
            rejected_code: c.rejected_code,
            rejected_msg: c.rejected_msg,
            nodelay: c.nodelay,
            buckets: Arc::new(new_buckets()),
        })
    }

    /// Uses the buckets stored under `key` (see [`crate::plugins::state`]).
    pub fn shared(mut self, key: &str) -> Self {
        self.buckets = crate::plugins::state::shared(key, new_buckets);
        self
    }

    #[cfg(test)]
    fn stored(&self) -> usize {
        self.buckets
            .shards
            .iter()
            .map(|s| s.lock().unwrap().len())
            .sum()
    }

    /// Admits one request for `key` at `now`: the delay it should wait, or
    /// `None` when rejected.
    fn incoming(&self, key: &str, now: Instant) -> Option<Duration> {
        self.sweep(now);
        let shard = &self.buckets.shards[shard_of(key, SHARDS)];
        let mut map = shard.lock().unwrap_or_else(|p| p.into_inner());
        let excess = match map.get(key) {
            Some(b) => {
                let excess =
                    (b.excess - self.rate * elapsed_ms(b.last, now) / 1000.0 + 1000.0).max(0.0);
                if excess > self.burst {
                    return None;
                }
                excess
            }
            None => 0.0,
        };
        map.insert(key.to_string(), Bucket { excess, last: now });
        Some(Duration::from_secs_f64(excess / self.rate))
    }

    /// At most once a second, forgets buckets that would act as empty ones.
    fn sweep(&self, now: Instant) {
        {
            let mut last = self
                .buckets
                .last_sweep
                .lock()
                .unwrap_or_else(|p| p.into_inner());
            match *last {
                Some(t) if elapsed_ms(t, now) < 1000.0 => return,
                None => {
                    *last = Some(now);
                    return;
                }
                Some(_) => *last = Some(now),
            }
        }
        for shard in &self.buckets.shards {
            let mut map = shard.lock().unwrap_or_else(|p| p.into_inner());
            map.retain(|_, b| self.rate * elapsed_ms(b.last, now) / 1000.0 < b.excess + 1000.0);
        }
    }
}

fn elapsed_ms(a: Instant, b: Instant) -> f64 {
    let d = if b >= a { b - a } else { a - b };
    d.as_secs_f64() * 1000.0
}

impl Plugin for LimitReq {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        1001
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let key = self.key.resolve(req, ctx);
        match self.incoming(&key, Instant::now()) {
            Some(delay) => {
                if delay >= Duration::from_millis(1) && !self.nodelay {
                    ctx.delay += delay;
                }
                Outcome::Continue
            }
            None => Outcome::Reply(match &self.rejected_msg {
                Some(m) => Reply::error(self.rejected_code, m),
                None => Reply::status_page(self.rejected_code),
            }),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use crate::plugins::Consumer;
    use serde_json::json;

    fn plugin(conf: Value) -> LimitReq {
        LimitReq::from_conf(&conf).unwrap()
    }

    #[test]
    fn bucket_math_matches_resty_limit_req() {
        // 2 per second, burst 1
        let p = plugin(json!({"rate": 2, "burst": 1, "key": "remote_addr"}));
        let t0 = Instant::now();
        assert_eq!(p.incoming("k", t0), Some(Duration::ZERO));
        // 1 excess request: waits 1/rate = 0.5s
        assert_eq!(p.incoming("k", t0), Some(Duration::from_millis(500)));
        // excess 2 > burst 1: rejected, state unchanged
        assert_eq!(p.incoming("k", t0), None);
        // 0.5s later one request has leaked: excess back to 1
        assert_eq!(
            p.incoming("k", t0 + Duration::from_millis(500)),
            Some(Duration::from_millis(500))
        );
        // much later: empty bucket
        assert_eq!(
            p.incoming("k", t0 + Duration::from_secs(10)),
            Some(Duration::ZERO)
        );
        // keys are independent
        assert_eq!(p.incoming("other", t0), Some(Duration::ZERO));
    }

    fn run(p: &LimitReq, req: &Req, ctx: &mut PluginCtx) -> Outcome {
        p.access(&req.info(), ctx, &Consumers::default())
    }

    #[test]
    fn rejects_and_delays() {
        let p = plugin(json!({"rate": 1, "burst": 1, "key": "remote_addr", "rejected_code": 429}));
        let req = Req::get("/");
        let mut ctx = PluginCtx::default();
        assert_eq!(run(&p, &req, &mut ctx), Outcome::Continue);
        assert_eq!(ctx.delay, Duration::ZERO);
        let mut ctx = PluginCtx::default();
        assert_eq!(run(&p, &req, &mut ctx), Outcome::Continue);
        assert!(ctx.delay > Duration::from_millis(900), "{:?}", ctx.delay);
        let mut ctx = PluginCtx::default();
        assert_eq!(
            run(&p, &req, &mut ctx),
            Outcome::Reply(Reply::status_page(429))
        );
        // other clients are not affected
        assert_eq!(
            run(
                &p,
                &Req::get("/").with_ip("10.9.9.9"),
                &mut PluginCtx::default()
            ),
            Outcome::Continue
        );
    }

    #[test]
    fn nodelay_and_message() {
        let p = plugin(
            json!({"rate": 1, "burst": 1, "key": "remote_addr", "nodelay": true, "rejected_msg": "slow down"}),
        );
        let req = Req::get("/");
        run(&p, &req, &mut PluginCtx::default());
        let mut ctx = PluginCtx::default();
        assert_eq!(run(&p, &req, &mut ctx), Outcome::Continue);
        assert_eq!(ctx.delay, Duration::ZERO);
        assert_eq!(
            run(&p, &req, &mut PluginCtx::default()),
            Outcome::Reply(Reply::error(503, "slow down"))
        );
    }

    #[test]
    fn keys() {
        let ctx = PluginCtx::default();
        let req = Req::get("/").header("x-api", "k1").with_ip("10.0.0.7");
        let key = |t: &str, k: &str| {
            LimitKey::parse(NAME, t, k)
                .unwrap()
                .resolve(&req.info(), &ctx)
        };
        assert_eq!(key("var", "http_x_api"), "k1");
        assert_eq!(key("var", "remote_addr"), "10.0.0.7");
        // missing: the client address
        assert_eq!(key("var", "http_x_missing"), "10.0.0.7");
        assert_eq!(
            key("var_combination", "$remote_addr $http_x_api"),
            "10.0.0.7 k1"
        );
        assert_eq!(
            key("var_combination", "$http_x_missing-$arg_none"),
            "10.0.0.7"
        );

        let with_consumer = PluginCtx {
            consumer: Some(Arc::new(Consumer::new("jack"))),
            ..Default::default()
        };
        let k = LimitKey::parse(NAME, "var", "consumer_name").unwrap();
        assert_eq!(k.resolve(&req.info(), &with_consumer), "jack");
    }

    #[test]
    fn idle_buckets_are_forgotten() {
        let p = plugin(json!({"rate": 10, "burst": 0, "key": "remote_addr"}));
        let t0 = Instant::now();
        for i in 0..1000 {
            p.incoming(&format!("k{i}"), t0);
        }
        assert_eq!(p.stored(), 1000);
        // a bucket is gone once it would act as an empty one again
        p.incoming("late", t0 + Duration::from_secs(5));
        assert_eq!(p.stored(), 1);
    }

    #[test]
    fn validation() {
        for bad in [
            json!({"rate": 0, "burst": 1, "key": "remote_addr"}),
            json!({"rate": 1, "burst": -1, "key": "remote_addr"}),
            json!({"rate": 1, "burst": 1}),
            json!({"rate": 1, "burst": 1, "key": "x", "key_type": "constant"}),
            json!({"rate": 1, "burst": 1, "key": "x", "rejected_code": 600}),
        ] {
            assert!(LimitReq::from_conf(&bad).is_err(), "{bad}");
        }
        assert_eq!(
            LimitReq::from_conf(&json!({"rate": 1, "burst": 1, "key": "x", "policy": "redis"}))
                .err(),
            Some(BuildError::Unsupported("limit-req policy redis".into()))
        );
    }
}
