//! `limit-count`: fixed-window request counting per key (local policy).
//! Compatible with the APISIX plugin configuration for `policy: local`.

use super::{BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo};
use serde::Deserialize;
use serde_json::Value;
use std::collections::HashMap;
use std::sync::Mutex;
use std::time::{Duration, Instant};

const SHARDS: usize = 16;

#[derive(Debug, Deserialize)]
struct Conf {
    count: u64,
    time_window: u64,
    #[serde(default = "default_key")]
    key: String,
    #[serde(default = "default_key_type")]
    key_type: String,
    #[serde(default = "default_rejected_code")]
    rejected_code: u16,
    #[serde(default)]
    rejected_msg: Option<String>,
    #[serde(default = "default_policy")]
    policy: String,
    #[serde(default = "default_true")]
    show_limit_quota_header: bool,
}

fn default_key() -> String {
    "remote_addr".into()
}
fn default_key_type() -> String {
    "var".into()
}
fn default_rejected_code() -> u16 {
    503
}
fn default_policy() -> String {
    "local".into()
}
fn default_true() -> bool {
    true
}

#[derive(Debug, Clone, Copy, PartialEq)]
enum Key {
    RemoteAddr,
    ConsumerName,
}

#[derive(Debug)]
struct Window {
    started: Instant,
    used: u64,
}

pub struct LimitCount {
    count: u64,
    window: Duration,
    key: Key,
    rejected_code: u16,
    rejected_msg: Option<String>,
    show_headers: bool,
    shards: Vec<Mutex<HashMap<String, Window>>>,
}

impl LimitCount {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = serde_json::from_value(conf.clone())
            .map_err(|e| BuildError::Invalid(format!("limit-count: {e}")))?;
        if c.count == 0 || c.time_window == 0 {
            return Err(BuildError::Invalid(
                "limit-count: count and time_window must be > 0".into(),
            ));
        }
        if c.policy != "local" {
            return Err(BuildError::Unsupported(format!(
                "limit-count policy {}",
                c.policy
            )));
        }
        let key = match (c.key_type.as_str(), c.key.as_str()) {
            ("var", "remote_addr") => Key::RemoteAddr,
            ("var", "consumer_name") => Key::ConsumerName,
            (t, k) => return Err(BuildError::Unsupported(format!("limit-count key {t}:{k}"))),
        };
        Ok(LimitCount {
            count: c.count,
            window: Duration::from_secs(c.time_window),
            key,
            rejected_code: c.rejected_code,
            rejected_msg: c.rejected_msg,
            show_headers: c.show_limit_quota_header,
            shards: (0..SHARDS).map(|_| Mutex::new(HashMap::new())).collect(),
        })
    }

    /// Counts one request for `key` at `now`. Returns (allowed, remaining, seconds to reset).
    fn take(&self, key: &str, now: Instant) -> (bool, u64, u64) {
        let shard = &self.shards[shard_of(key)];
        let mut map = shard.lock().unwrap_or_else(|p| p.into_inner());
        let w = map.entry(key.to_string()).or_insert(Window {
            started: now,
            used: 0,
        });
        if now.duration_since(w.started) >= self.window {
            w.started = now;
            w.used = 0;
        }
        let reset = self
            .window
            .saturating_sub(now.duration_since(w.started))
            .as_secs();
        if w.used >= self.count {
            return (false, 0, reset);
        }
        w.used += 1;
        (true, self.count - w.used, reset)
    }
}

impl Plugin for LimitCount {
    fn name(&self) -> &'static str {
        "limit-count"
    }

    fn priority(&self) -> i32 {
        1002
    }

    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _consumers: &Consumers) -> Outcome {
        let key = match self.key {
            Key::RemoteAddr => req.client_ip,
            // APISIX falls back to the client address when the key is empty
            Key::ConsumerName => ctx.consumer.as_deref().unwrap_or(req.client_ip),
        };
        let (allowed, remaining, reset) = self.take(key, Instant::now());
        let headers = if self.show_headers {
            vec![
                ("X-RateLimit-Limit".to_string(), self.count.to_string()),
                ("X-RateLimit-Remaining".to_string(), remaining.to_string()),
                ("X-RateLimit-Reset".to_string(), reset.to_string()),
            ]
        } else {
            vec![]
        };
        if allowed {
            ctx.response_headers.extend(headers);
            return Outcome::Continue;
        }
        let mut reply = match &self.rejected_msg {
            Some(msg) => Reply::message(self.rejected_code, msg),
            None => Reply {
                status: self.rejected_code,
                headers: vec![],
                body: String::new(),
            },
        };
        reply.headers.extend(headers);
        Outcome::Reply(reply)
    }
}

fn shard_of(key: &str) -> usize {
    // FNV-1a, enough to spread keys over the shards
    let mut h: u64 = 0xcbf29ce484222325;
    for b in key.bytes() {
        h ^= b as u64;
        h = h.wrapping_mul(0x100000001b3);
    }
    (h as usize) % SHARDS
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn header<'a>(ctx: &'a PluginCtx, name: &str) -> Option<&'a str> {
        ctx.response_headers
            .iter()
            .find(|(k, _)| k == name)
            .map(|(_, v)| v.as_str())
    }

    #[test]
    fn allows_up_to_count_then_rejects_with_configured_code() {
        let p =
            LimitCount::from_conf(&json!({"count": 2, "time_window": 60, "rejected_code": 429}))
                .unwrap();
        let c = Consumers::default();
        for remaining in ["1", "0"] {
            let mut ctx = PluginCtx::default();
            assert_eq!(
                p.access(&Req::get("/").info(), &mut ctx, &c),
                Outcome::Continue
            );
            assert_eq!(header(&ctx, "X-RateLimit-Limit"), Some("2"));
            assert_eq!(header(&ctx, "X-RateLimit-Remaining"), Some(remaining));
        }
        let mut ctx = PluginCtx::default();
        match p.access(&Req::get("/").info(), &mut ctx, &c) {
            Outcome::Reply(r) => {
                assert_eq!(r.status, 429);
                assert!(r
                    .headers
                    .iter()
                    .any(|(k, v)| k == "X-RateLimit-Remaining" && v == "0"));
            }
            other => panic!("expected rejection, got {other:?}"),
        }
    }

    #[test]
    fn default_rejected_code_is_503_like_apisix() {
        let p = LimitCount::from_conf(&json!({"count": 1, "time_window": 60})).unwrap();
        let c = Consumers::default();
        let mut ctx = PluginCtx::default();
        p.access(&Req::get("/").info(), &mut ctx, &c);
        assert!(
            matches!(p.access(&Req::get("/").info(), &mut ctx, &c), Outcome::Reply(r) if r.status == 503)
        );
    }

    #[test]
    fn counts_each_remote_address_separately() {
        let p = LimitCount::from_conf(&json!({"count": 1, "time_window": 60})).unwrap();
        let c = Consumers::default();
        let mut ctx = PluginCtx::default();
        assert_eq!(
            p.access(&Req::get("/").with_ip("1.1.1.1").info(), &mut ctx, &c),
            Outcome::Continue
        );
        assert_eq!(
            p.access(&Req::get("/").with_ip("2.2.2.2").info(), &mut ctx, &c),
            Outcome::Continue
        );
    }

    #[test]
    fn counts_by_consumer_name() {
        let p =
            LimitCount::from_conf(&json!({"count": 1, "time_window": 60, "key": "consumer_name"}))
                .unwrap();
        let c = Consumers::default();
        let mut alice = PluginCtx {
            consumer: Some("alice".into()),
            ..Default::default()
        };
        let mut bob = PluginCtx {
            consumer: Some("bob".into()),
            ..Default::default()
        };
        assert_eq!(
            p.access(&Req::get("/").with_ip("1.1.1.1").info(), &mut alice, &c),
            Outcome::Continue
        );
        assert_eq!(
            p.access(&Req::get("/").with_ip("1.1.1.1").info(), &mut bob, &c),
            Outcome::Continue
        );
        assert!(matches!(
            p.access(&Req::get("/").info(), &mut alice, &c),
            Outcome::Reply(_)
        ));
    }

    #[test]
    fn window_resets_after_time_window() {
        let p = LimitCount::from_conf(&json!({"count": 1, "time_window": 10})).unwrap();
        let t0 = Instant::now();
        assert!(p.take("k", t0).0);
        assert!(!p.take("k", t0 + Duration::from_secs(9)).0);
        let (allowed, remaining, _) = p.take("k", t0 + Duration::from_secs(10));
        assert!(allowed);
        assert_eq!(remaining, 0);
    }

    #[test]
    fn unsupported_policies_and_keys_are_rejected_at_build() {
        assert!(matches!(
            LimitCount::from_conf(&json!({"count": 1, "time_window": 1, "policy": "redis"})),
            Err(BuildError::Unsupported(_))
        ));
        assert!(matches!(
            LimitCount::from_conf(&json!({"count": 1, "time_window": 1, "key": "http_x_user"})),
            Err(BuildError::Unsupported(_))
        ));
        assert!(matches!(
            LimitCount::from_conf(&json!({"count": 0, "time_window": 1})),
            Err(BuildError::Invalid(_))
        ));
    }
}
