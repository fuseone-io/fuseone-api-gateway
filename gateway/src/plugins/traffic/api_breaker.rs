// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `api-breaker`: stops proxying to a host and URI whose upstream keeps
//! failing, for a time that doubles with each run of failures.
//!
//! As in APISIX, the state is keyed by host and URI only, so it is shared by
//! every route (and configuration) that uses the plugin for them.

use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use crate::vars::Template;
use schemars::JsonSchema;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::collections::HashMap;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{SystemTime, UNIX_EPOCH};

const NAME: &str = "api-breaker";
const SHARDS: usize = 16;
/// Entries untouched this long are forgotten (APISIX's shared dict evicts
/// them when it runs out of room instead).
const IDLE_SECS: u64 = 3600;

#[derive(Deserialize, JsonSchema)]
struct HeaderConf {
    key: String,
    value: String,
}

#[derive(Deserialize, Serialize, JsonSchema)]
struct Unhealthy {
    #[serde(default = "default_unhealthy_statuses")]
    http_statuses: Vec<u16>,
    #[serde(default = "default_three")]
    failures: u64,
}

#[derive(Deserialize, Serialize, JsonSchema)]
struct Healthy {
    #[serde(default = "default_healthy_statuses")]
    http_statuses: Vec<u16>,
    #[serde(default = "default_three")]
    successes: u64,
}

fn default_unhealthy_statuses() -> Vec<u16> {
    vec![500]
}
fn default_healthy_statuses() -> Vec<u16> {
    vec![200]
}
fn default_three() -> u64 {
    3
}
fn default_max() -> u64 {
    300
}
fn default_unhealthy() -> Unhealthy {
    Unhealthy {
        http_statuses: default_unhealthy_statuses(),
        failures: 3,
    }
}
fn default_healthy() -> Healthy {
    Healthy {
        http_statuses: default_healthy_statuses(),
        successes: 3,
    }
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    break_response_code: u16,
    break_response_body: Option<String>,
    break_response_headers: Option<Vec<HeaderConf>>,
    #[serde(default = "default_max")]
    max_breaker_sec: u64,
    #[serde(default = "default_unhealthy")]
    unhealthy: Unhealthy,
    #[serde(default = "default_healthy")]
    healthy: Healthy,
}

#[derive(Debug, Default)]
struct Entry {
    unhealthy: u64,
    healthy: u64,
    /// When the last run of failures tripped the breaker.
    tripped: Option<u64>,
    touched: u64,
}

#[derive(Debug)]
struct Breakers {
    shards: Vec<Mutex<HashMap<String, Entry>>>,
    last_sweep: AtomicU64,
}

impl Breakers {
    fn new() -> Self {
        Breakers {
            shards: (0..SHARDS).map(|_| Mutex::default()).collect(),
            last_sweep: AtomicU64::new(0),
        }
    }

    fn shard(&self, key: &str) -> std::sync::MutexGuard<'_, HashMap<String, Entry>> {
        self.shards[crate::plugins::limit_req::shard_of(key, SHARDS)]
            .lock()
            .unwrap_or_else(|p| p.into_inner())
    }

    fn sweep(&self, now: u64) {
        let last = self.last_sweep.load(Ordering::Relaxed);
        if now < last + 60
            || self
                .last_sweep
                .compare_exchange(last, now, Ordering::Relaxed, Ordering::Relaxed)
                .is_err()
        {
            return;
        }
        for shard in &self.shards {
            let mut map = shard.lock().unwrap_or_else(|p| p.into_inner());
            map.retain(|_, e| e.touched + IDLE_SECS >= now);
        }
    }
}

#[derive(Debug)]
pub struct ApiBreaker {
    code: u16,
    body: Option<String>,
    headers: Vec<(String, Template)>,
    max_secs: u64,
    unhealthy: Vec<u16>,
    failures: u64,
    healthy: Vec<u16>,
    successes: u64,
    state: Arc<Breakers>,
}

fn now() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_secs())
}

fn unique(list: &[u16]) -> bool {
    list.iter().enumerate().all(|(i, s)| !list[..i].contains(s))
}

impl ApiBreaker {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if !(200..=599).contains(&c.break_response_code) {
            return Err(invalid(NAME, "break_response_code must be 200 to 599"));
        }
        if c.max_breaker_sec < 3 {
            return Err(invalid(NAME, "max_breaker_sec must be at least 3"));
        }
        let u = &c.unhealthy.http_statuses;
        if u.is_empty() || !unique(u) || u.iter().any(|s| !(500..=599).contains(s)) {
            return Err(invalid(
                NAME,
                "unhealthy.http_statuses must be distinct 5xx codes",
            ));
        }
        let h = &c.healthy.http_statuses;
        if h.is_empty() || !unique(h) || h.iter().any(|s| !(200..=499).contains(s)) {
            return Err(invalid(
                NAME,
                "healthy.http_statuses must be distinct 2xx-4xx codes",
            ));
        }
        if c.unhealthy.failures == 0 || c.healthy.successes == 0 {
            return Err(invalid(NAME, "failures and successes must be at least 1"));
        }
        let mut headers = Vec::new();
        for h in c.break_response_headers.unwrap_or_default() {
            if h.key.is_empty() || h.value.is_empty() {
                return Err(invalid(
                    NAME,
                    "break_response_headers need a key and a value",
                ));
            }
            headers.push((h.key, Template::parse(&h.value)));
        }
        Ok(ApiBreaker {
            code: c.break_response_code,
            body: c.break_response_body,
            headers,
            max_secs: c.max_breaker_sec,
            unhealthy: c.unhealthy.http_statuses,
            failures: c.unhealthy.failures,
            healthy: c.healthy.http_statuses,
            successes: c.healthy.successes,
            state: crate::plugins::state::shared(NAME, Breakers::new),
        })
    }

    /// Whether requests for `key` are cut off at `now` (seconds).
    fn check(&self, key: &str, now: u64) -> Option<Reply> {
        let tripped = {
            let map = self.state.shard(key);
            let e = map.get(key).filter(|e| e.unhealthy > 0)?;
            let tripped = e.tripped.filter(|t| t + self.max_secs >= now)?;
            let runs = (e.unhealthy / self.failures).max(1);
            let secs = if runs >= 63 { u64::MAX } else { 1u64 << runs };
            tripped.saturating_add(secs.min(self.max_secs))
        };
        (tripped >= now).then(|| match &self.body {
            Some(body) => Reply {
                status: self.code,
                headers: vec![("content-type".into(), "text/plain".into())],
                body: body.clone(),
            },
            None => Reply::status_page(self.code),
        })
    }

    /// Accounts for an upstream answer for `key` at `now`.
    fn record(&self, key: &str, status: u16, now: u64) {
        self.state.sweep(now);
        let mut map = self.state.shard(key);
        if self.unhealthy.contains(&status) {
            let e = map.entry(key.to_string()).or_default();
            e.unhealthy += 1;
            e.healthy = 0;
            e.touched = now;
            if e.unhealthy.is_multiple_of(self.failures) {
                e.tripped = Some(now);
            }
        } else if self.healthy.contains(&status) {
            let Some(e) = map.get_mut(key).filter(|e| e.unhealthy > 0) else {
                return;
            };
            e.healthy += 1;
            e.touched = now;
            if e.healthy >= self.successes {
                map.remove(key);
            }
        }
    }
}

fn key(req: &RequestInfo) -> String {
    format!("{}{}", req.host, req.path)
}

impl Plugin for ApiBreaker {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        1005
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        let Some(mut reply) = self.check(&key(req), now()) else {
            return Outcome::Continue;
        };
        if self.body.is_some() {
            reply.set_headers(
                self.headers
                    .iter()
                    .map(|(k, t)| (k.clone(), t.resolve_req(req, ctx).0)),
            );
        }
        Outcome::Reply(reply)
    }
    fn on_response(&self) -> bool {
        true
    }
    fn log(&self, req: &RequestInfo, ctx: &mut PluginCtx) {
        if let Some(status) = ctx.upstream_status {
            self.record(&key(req), status, now());
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn breaker(conf: Value) -> ApiBreaker {
        ApiBreaker::from_conf(&conf).unwrap()
    }

    fn status(r: &Option<crate::plugins::Reply>) -> Option<u16> {
        r.as_ref().map(|r| r.status)
    }

    #[test]
    fn trips_after_failures_and_breaks_for_two_seconds() {
        let b = breaker(json!({"break_response_code": 502,
            "unhealthy": {"http_statuses": [500, 503], "failures": 3}}));
        b.record("h/a", 500, 100);
        b.record("h/a", 503, 100);
        assert_eq!(status(&b.check("h/a", 100)), None, "2 of 3 failures");
        b.record("h/a", 404, 100); // not listed: ignored
        assert_eq!(status(&b.check("h/a", 100)), None);
        b.record("h/a", 500, 100);
        assert_eq!(status(&b.check("h/a", 101)), Some(502));
        assert_eq!(
            status(&b.check("h/a", 102)),
            Some(502),
            "2^1 seconds, inclusive"
        );
        assert_eq!(status(&b.check("h/a", 103)), None);
        assert_eq!(
            status(&b.check("h/b", 101)),
            None,
            "other URIs are not affected"
        );
    }

    #[test]
    fn breaks_longer_each_run_up_to_max_breaker_sec() {
        let b = breaker(json!({"break_response_code": 503, "max_breaker_sec": 5,
            "unhealthy": {"failures": 1}}));
        b.record("k", 500, 0);
        assert_eq!(status(&b.check("k", 2)), Some(503));
        assert_eq!(status(&b.check("k", 3)), None);
        b.record("k", 500, 10); // second failure: 2^2 seconds
        assert_eq!(status(&b.check("k", 14)), Some(503));
        assert_eq!(status(&b.check("k", 15)), None);
        b.record("k", 500, 20); // third: 2^3, capped at 5
        assert_eq!(status(&b.check("k", 25)), Some(503));
        assert_eq!(status(&b.check("k", 26)), None);
    }

    #[test]
    fn successes_reset_the_breaker() {
        let b = breaker(json!({"break_response_code": 502,
            "unhealthy": {"failures": 2}, "healthy": {"http_statuses": [200], "successes": 2}}));
        b.record("k", 200, 0); // healthy without failures: nothing to reset
        b.record("k", 500, 0);
        b.record("k", 200, 0);
        b.record("k", 200, 0); // reset: the next failure starts a new count
        b.record("k", 500, 10);
        assert_eq!(status(&b.check("k", 10)), None, "1 of 2 failures");
        b.record("k", 500, 10);
        assert_eq!(status(&b.check("k", 10)), Some(502));
    }

    #[test]
    fn break_response_with_body_and_headers() {
        let b = breaker(
            json!({"break_response_code": 599, "break_response_body": "down",
            "break_response_headers": [{"key": "X-Route", "value": "$route_id"}],
            "unhealthy": {"failures": 1}}),
        );
        b.record("api.example.com/x", 500, now());
        let mut ctx = PluginCtx::default();
        let out = b.access(&Req::get("/x").info(), &mut ctx, &Consumers::default());
        let Outcome::Reply(r) = out else {
            panic!("expected a reply")
        };
        assert_eq!((r.status, r.body.as_str()), (599, "down"));
        assert!(r.headers.contains(&("X-Route".into(), "r1".into())));

        // without a body: the status page
        let b = breaker(json!({"break_response_code": 503, "unhealthy": {"failures": 1}}));
        b.record("k", 500, 0);
        assert!(b.check("k", 0).unwrap().body.contains("503"));
    }

    #[test]
    fn the_log_phase_counts_upstream_answers_only() {
        let b = breaker(json!({"break_response_code": 502, "unhealthy": {"failures": 1}}));
        assert!(b.on_response());
        let req = Req::get("/y");
        let mut ctx = PluginCtx::default();
        b.log(&req.info(), &mut ctx); // answered by a plugin: no upstream status
        assert!(b.check("api.example.com/y", now()).is_none());
        ctx.upstream_status = Some(500);
        b.log(&req.info(), &mut ctx);
        assert!(b.check("api.example.com/y", now()).is_some());
    }

    #[test]
    fn invalid_configurations() {
        for conf in [
            json!({}),
            json!({"break_response_code": 199}),
            json!({"break_response_code": 600}),
            json!({"break_response_code": 502, "max_breaker_sec": 2}),
            json!({"break_response_code": 502, "unhealthy": {"http_statuses": [499]}}),
            json!({"break_response_code": 502, "unhealthy": {"failures": 0}}),
            json!({"break_response_code": 502, "healthy": {"http_statuses": [500]}}),
            json!({"break_response_code": 502, "healthy": {"successes": 0}}),
            json!({"break_response_code": 502, "break_response_headers": [{"key": "", "value": "v"}]}),
        ] {
            assert!(ApiBreaker::from_conf(&conf).is_err(), "{conf}");
        }
    }

    #[test]
    fn review_breaker_content_type() {
        let b = breaker(
            json!({"break_response_code":503,"break_response_body":"{}","unhealthy":{"failures":1},
            "break_response_headers":[{"key":"Content-Type","value":"application/json"}]}),
        );
        b.record("api.example.com/x", 500, now());
        let out = b.access(
            &Req::get("/x").info(),
            &mut PluginCtx::default(),
            &Consumers::default(),
        );
        let Outcome::Reply(r) = out else {
            panic!("expected reply")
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
