// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 FuseOne. The Redis scripts (COMMIT_SCRIPT, CHECK_INCR_SCRIPT) are
// taken from Apache APISIX 3.21 (apisix/plugins/limit-count/util.lua and
// sliding-window/store/redis.lua), licensed to the Apache Software Foundation
// (ASF) under one or more contributor license agreements, Apache License 2.0;
// see NOTICE. Changes: embedded in this Rust implementation.

//! `limit-count`: requests counted per key in a fixed or sliding window, in
//! this gateway's memory (`policy: local`) or in Redis (`redis`,
//! `redis-cluster`, `redis-sentinel`), as APISIX 3.21's limit-count.
//!
//! The key is a variable (`key_type: var`), a `$var` template
//! (`var_combination`) or a constant; with `rules`, each rule has its own
//! count, window and key template. `count` and `time_window` may be
//! templates too, resolved per request. A `group` shares one counter
//! between every route that names it.
//!
//! Not supported: `sync_interval` (accepted, but every request is counted
//! in Redis at once, which is stricter).

use super::limit_req::LimitKey;
use crate::lua::lua_number;
use crate::plugins::{
    invalid, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use crate::redis::{self, Client, Endpoint, Script};
use crate::vars::Template;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::collections::{HashMap, HashSet};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

const NAME: &str = "limit-count";
const SHARDS: usize = 16;
/// The prefix of the counters in Redis, as APISIX names them.
const REDIS_PREFIX: &str = "plugin-limit-count";
/// APISIX's storage-format version of the fixed-window Redis counters.
const KEY_VERSION: &str = "v1";
const NO_DELAYED_SYNC: f64 = -1.0;

/// APISIX's fixed-window script: counts `cost` and answers the count and
/// the milliseconds left in the window.
const COMMIT_SCRIPT: &str = r#"
    assert(tonumber(ARGV[3]) >= 0, "cost must be at least 0")
    local ttl = redis.call('pttl', KEYS[1])
    if ttl < 0 then
        redis.call('set', KEYS[1], ARGV[3], 'EX', ARGV[2])
        return {ARGV[3], ARGV[2] * 1000}
    end
    return {redis.call('incrby', KEYS[1], ARGV[3]), ttl}
"#;

/// APISIX's sliding-window script: accepts and counts, or refuses, in one
/// step; answers `{accepted, count, previous window's count}`.
const CHECK_INCR_SCRIPT: &str = r#"
    local cost = tonumber(ARGV[1])
    local limit = tonumber(ARGV[2])
    local window_size = tonumber(ARGV[3])
    local remaining_time = tonumber(ARGV[4])
    local expiry = ARGV[5]
    local last = tonumber(ARGV[6])
    if last > limit then
        last = limit
    end

    local cur_ttl = redis.call('pttl', KEYS[1])
    local cur = 0
    if cur_ttl >= 0 then
        cur = tonumber(redis.call('get', KEYS[1]) or 0)
    end

    local estimated = last / window_size * remaining_time + cur
    if cur >= limit or estimated >= limit then
        return {0, cur, last}
    end

    local new
    if cur_ttl < 0 then
        redis.call('set', KEYS[1], cost, 'EX', expiry)
        new = cost
    else
        new = redis.call('incrby', KEYS[1], cost)
    end
    return {1, new, last}
"#;

fn commit_script() -> &'static Script {
    static S: OnceLock<Script> = OnceLock::new();
    S.get_or_init(|| Script::new(COMMIT_SCRIPT))
}

fn check_incr_script() -> &'static Script {
    static S: OnceLock<Script> = OnceLock::new();
    S.get_or_init(|| Script::new(CHECK_INCR_SCRIPT))
}

fn var() -> String {
    "var".into()
}
fn remote_addr() -> String {
    "remote_addr".into()
}
fn fixed() -> String {
    "fixed".into()
}
fn local() -> String {
    "local".into()
}
fn code_503() -> u16 {
    503
}
fn yes() -> bool {
    true
}
fn no_sync() -> f64 {
    NO_DELAYED_SYNC
}

#[derive(Deserialize, JsonSchema)]
struct RuleConf {
    #[schemars(with = "crate::plugins::schema::IntegerOrString")]
    count: Value,
    #[schemars(with = "crate::plugins::schema::IntegerOrString")]
    time_window: Value,
    key: String,
    header_prefix: Option<String>,
}

#[derive(Deserialize, JsonSchema)]
struct SentinelConf {
    host: String,
    port: u16,
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    #[schemars(with = "Option<crate::plugins::schema::IntegerOrString>")]
    count: Option<Value>,
    #[schemars(with = "Option<crate::plugins::schema::IntegerOrString>")]
    time_window: Option<Value>,
    #[serde(default = "fixed")]
    #[schemars(extend("enum" = ["fixed", "sliding"]))]
    window_type: String,
    rules: Option<Vec<RuleConf>>,
    group: Option<String>,
    #[serde(default = "remote_addr")]
    key: String,
    #[serde(default = "var")]
    #[schemars(extend("enum" = ["var", "var_combination", "constant"]))]
    key_type: String,
    #[serde(default = "code_503")]
    #[schemars(range(min = 200, max = 599))]
    rejected_code: u16,
    rejected_msg: Option<String>,
    #[serde(default = "local")]
    #[schemars(extend("enum" = ["local", "redis", "redis-cluster", "redis-sentinel"]))]
    policy: String,
    #[serde(default)]
    allow_degradation: bool,
    #[serde(default = "yes")]
    show_limit_quota_header: bool,
    #[serde(default = "no_sync")]
    sync_interval: f64,

    redis_host: Option<String>,
    redis_port: Option<u16>,
    redis_username: Option<String>,
    redis_password: Option<String>,
    redis_database: Option<u32>,
    redis_timeout: Option<u64>,
    #[serde(default)]
    redis_ssl: bool,
    #[serde(default)]
    redis_ssl_verify: bool,
    redis_server_name: Option<String>,
    redis_keepalive_timeout: Option<u64>,
    redis_keepalive_pool: Option<usize>,

    redis_cluster_nodes: Option<Vec<String>>,
    redis_cluster_name: Option<String>,
    #[serde(default)]
    redis_cluster_ssl: bool,
    #[serde(default)]
    redis_cluster_ssl_verify: bool,

    redis_sentinels: Option<Vec<SentinelConf>>,
    redis_master_name: Option<String>,
    #[schemars(extend("enum" = ["master", "slave"], "default" = "master"))]
    redis_role: Option<String>,
    redis_connect_timeout: Option<u64>,
    redis_read_timeout: Option<u64>,
    sentinel_username: Option<String>,
    sentinel_password: Option<String>,
}

/// `count` or `time_window`: a positive integer, or a template resolved per
/// request.
#[derive(Debug, Clone)]
enum Amount {
    Fixed(u64),
    Template(Template),
}

impl Amount {
    fn parse(field: &str, v: &Value) -> Result<Self, BuildError> {
        match v {
            Value::String(s) => Ok(Amount::Template(Template::parse(s))),
            Value::Number(n) => match n.as_u64() {
                Some(n) if n > 0 => Ok(Amount::Fixed(n)),
                _ => Err(invalid(NAME, format!("{field} must be an integer > 0"))),
            },
            _ => Err(invalid(
                NAME,
                format!("{field} must be an integer or a string"),
            )),
        }
    }

    /// The value for this request, or why it has none (APISIX's messages).
    fn resolve(&self, req: &RequestInfo, ctx: &PluginCtx) -> Result<u64, String> {
        let t = match self {
            Amount::Fixed(n) => return Ok(*n),
            Amount::Template(t) => t,
        };
        let text = t.resolve_req(req, ctx).0;
        let v: f64 = text
            .trim()
            .parse()
            .map_err(|_| "resolved value is not a number".to_string())?;
        if v <= 0.0 {
            return Err(format!(
                "resolved value must be a positive number, got: {}",
                lua_number(v)
            ));
        }
        if v.fract() != 0.0 {
            return Err(format!(
                "resolved value must be an integer, got: {}",
                lua_number(v)
            ));
        }
        if v > 9_007_199_254_740_991.0 {
            return Err(format!(
                "resolved value exceeds safe integer range (2^53-1), got: {}",
                lua_number(v)
            ));
        }
        Ok(v as u64)
    }
}

#[derive(Debug, Clone)]
enum RuleKey {
    /// The single-rule form's `var` or `var_combination` key.
    Single(LimitKey),
    Constant(String),
    /// A rule's key template: the rule applies only when some variable of
    /// it has a value.
    Template(Template),
}

#[derive(Debug, Clone)]
struct Rule {
    count: Amount,
    window: Amount,
    key: RuleKey,
    header_prefix: Option<String>,
}

/// A rule as it applies to one request.
struct Applied<'a> {
    rule: &'a Rule,
    limit: u64,
    window: u64,
    key: String,
}

/// What a counter answered: whether the request is allowed, what is left
/// and the seconds until the window resets.
#[derive(Debug, Clone, Copy, PartialEq)]
struct Taken {
    allowed: bool,
    remaining: f64,
    reset: f64,
}

#[derive(Debug, Clone, Copy, PartialEq)]
enum WindowType {
    Fixed,
    Sliding,
}

/// Counters kept in this gateway's memory.
struct Local {
    fixed: Vec<Mutex<HashMap<String, FixedWindow>>>,
    /// Sliding-window counters by `<key>.<window id>.counter`.
    sliding: Vec<Mutex<HashMap<String, (u64, Instant)>>>,
    last_sweep: Mutex<Option<Instant>>,
}

#[derive(Debug)]
struct FixedWindow {
    expires: Instant,
    used: u64,
}

fn new_local() -> Local {
    Local {
        fixed: (0..SHARDS).map(|_| Mutex::new(HashMap::new())).collect(),
        sliding: (0..SHARDS).map(|_| Mutex::new(HashMap::new())).collect(),
        last_sweep: Mutex::new(None),
    }
}

fn lock<T>(m: &Mutex<T>) -> std::sync::MutexGuard<'_, T> {
    m.lock().unwrap_or_else(|p| p.into_inner())
}

impl Local {
    /// At most once a second, forgets counters whose window ended.
    fn sweep(&self, now: Instant) {
        {
            let mut last = lock(&self.last_sweep);
            match *last {
                Some(t) if now.saturating_duration_since(t) < Duration::from_secs(1) => return,
                _ => *last = Some(now),
            }
        }
        for shard in &self.fixed {
            lock(shard).retain(|_, w| w.expires > now);
        }
        for shard in &self.sliding {
            lock(shard).retain(|_, (_, expires)| *expires > now);
        }
    }

    /// resty.limit.count: the window starts with its first request, and
    /// refused requests count too.
    fn take_fixed(&self, key: &str, limit: u64, window: u64, cost: u64, now: Instant) -> Taken {
        self.sweep(now);
        let mut map = lock(&self.fixed[super::limit_req::shard_of(key, SHARDS)]);
        let w = map.entry(key.to_string()).or_insert(FixedWindow {
            expires: now,
            used: 0,
        });
        if w.expires <= now {
            w.expires = now + Duration::from_secs(window);
            w.used = 0;
        }
        w.used = w.used.saturating_add(cost);
        let reset = w.expires.saturating_duration_since(now).as_secs_f64();
        if w.used > limit {
            return Taken {
                allowed: false,
                remaining: 0.0,
                reset,
            };
        }
        Taken {
            allowed: true,
            remaining: (limit - w.used) as f64,
            reset,
        }
    }

    /// APISIX's sliding window over the shared dict.
    fn take_sliding(
        &self,
        key: &str,
        limit: u64,
        window: u64,
        cost: u64,
        wall: f64,
        now: Instant,
    ) -> Taken {
        self.sweep(now);
        let (current, last, remaining_time) = sliding_keys(key, window, wall);
        let get = |k: &str| {
            lock(&self.sliding[super::limit_req::shard_of(k, SHARDS)])
                .get(k)
                .filter(|(_, expires)| *expires > now)
                .map_or(0, |(n, _)| *n)
        };
        let last_count = get(&last).min(limit);
        let mut map = lock(&self.sliding[super::limit_req::shard_of(&current, SHARDS)]);
        let entry = map
            .entry(current)
            .or_insert((0, now + Duration::from_secs(window * 2)));
        if entry.1 <= now {
            *entry = (0, now + Duration::from_secs(window * 2));
        }
        let cur = entry.0;
        let estimated = last_count as f64 / window as f64 * remaining_time + cur as f64;
        if cur >= limit || estimated >= limit as f64 {
            return sliding_taken(false, cur, last_count, limit, window, remaining_time);
        }
        entry.0 = cur.saturating_add(cost);
        sliding_taken(true, entry.0, last_count, limit, window, remaining_time)
    }
}

/// The current and previous window counters of `key` at `wall` (seconds
/// since the epoch), and the seconds left in the current window.
fn sliding_keys(key: &str, window: u64, wall: f64) -> (String, String, f64) {
    let size = window as f64;
    let id = |t: f64| lua_number((t / size).floor());
    let remaining_time = size - wall % size;
    (
        format!("{key}.{}.counter", id(wall)),
        format!("{key}.{}.counter", id(wall - size)),
        remaining_time,
    )
}

/// sliding-window.lua's answer from what the store decided.
fn sliding_taken(
    accepted: bool,
    count: u64,
    last: u64,
    limit: u64,
    window: u64,
    remaining_time: f64,
) -> Taken {
    let ceil2 = |x: f64| (x * 100.0).ceil() / 100.0;
    let last_rate = last as f64 / window as f64;
    if !accepted {
        let reset = if count >= limit || last_rate == 0.0 {
            remaining_time
        } else {
            (remaining_time - (limit as f64 - count as f64) / last_rate).max(0.0)
        };
        return Taken {
            allowed: false,
            remaining: 0.0,
            reset: ceil2(reset),
        };
    }
    Taken {
        allowed: true,
        remaining: (limit as f64 - count as f64 - last_rate * remaining_time).floor(),
        reset: ceil2(remaining_time),
    }
}

enum Store {
    Local(Arc<Local>),
    Redis(Client),
}

pub struct LimitCount {
    rules: Vec<Rule>,
    window_type: WindowType,
    group: Option<String>,
    rejected_code: u16,
    rejected_msg: Option<String>,
    allow_degradation: bool,
    show_headers: bool,
    store: Store,
    /// Prepended to every key: the group, or who configured the plugin.
    prefix: String,
    /// The plugin counting (APISIX names the Redis keys `plugin-<name>`).
    redis_prefix: &'static str,
    /// Limit, remaining and reset header names, when not the metadata's.
    header_base: Option<[String; 3]>,
}

/// One counter of a request, owned, for counting after the response.
struct Owned {
    key: String,
    limit: u64,
    window: u64,
}

fn timeout(ms: Option<u64>, default: u64) -> Duration {
    Duration::from_millis(ms.unwrap_or(default))
}

fn redis_client(c: &Conf) -> Result<Option<Client>, BuildError> {
    let keepalive = timeout(c.redis_keepalive_timeout, 10_000);
    let pool_size = c.redis_keepalive_pool.unwrap_or(100);
    if c.redis_keepalive_timeout.is_some_and(|t| t < 1000) {
        return Err(invalid(NAME, "redis_keepalive_timeout must be >= 1000"));
    }
    match c.policy.as_str() {
        "local" => Ok(None),
        "redis" => {
            let host = c
                .redis_host
                .as_deref()
                .filter(|h| h.len() >= 2)
                .ok_or_else(|| invalid(NAME, "redis_host is required by policy redis"))?;
            let mut ep = Endpoint::new(host, c.redis_port.unwrap_or(6379));
            ep.username = c.redis_username.clone();
            ep.password = c.redis_password.clone();
            ep.database = c.redis_database.unwrap_or(0);
            ep.timeout = timeout(c.redis_timeout, 1000);
            ep.keepalive = keepalive;
            ep.pool_size = pool_size;
            ep.tls = c.redis_ssl.then(|| redis::Tls {
                verify: c.redis_ssl_verify,
                server_name: c.redis_server_name.clone(),
            });
            Ok(Some(Client::Single(redis::node(ep))))
        }
        "redis-cluster" => {
            let nodes = c
                .redis_cluster_nodes
                .as_ref()
                .filter(|n| !n.is_empty())
                .ok_or_else(|| invalid(NAME, "redis_cluster_nodes is required"))?;
            if c.redis_cluster_name.is_none() {
                return Err(invalid(NAME, "redis_cluster_name is required"));
            }
            let seeds = nodes
                .iter()
                .map(|n| {
                    redis::parse_node(n)
                        .ok_or_else(|| invalid(NAME, format!("invalid cluster node {n}")))
                })
                .collect::<Result<Vec<_>, _>>()?;
            let mut ep = Endpoint::new("", 0);
            ep.password = c.redis_password.clone();
            ep.timeout = timeout(c.redis_timeout, 1000);
            ep.keepalive = keepalive;
            ep.pool_size = pool_size;
            ep.tls = c.redis_cluster_ssl.then_some(redis::Tls {
                verify: c.redis_cluster_ssl_verify,
                server_name: None,
            });
            Ok(Some(Client::Cluster(redis::Cluster::shared(seeds, ep))))
        }
        "redis-sentinel" => {
            let sentinels = c
                .redis_sentinels
                .as_ref()
                .filter(|s| !s.is_empty())
                .ok_or_else(|| invalid(NAME, "redis_sentinels is required"))?;
            let master = c
                .redis_master_name
                .as_deref()
                .filter(|m| !m.is_empty())
                .ok_or_else(|| invalid(NAME, "redis_master_name is required"))?;
            let replica = match c.redis_role.as_deref().unwrap_or("master") {
                "master" => false,
                "slave" => true,
                other => return Err(invalid(NAME, format!("invalid redis_role {other}"))),
            };
            // lua-resty-redis-connector: one timeout to connect, one to read
            let read = timeout(c.redis_read_timeout, 1000);
            let connect = timeout(c.redis_connect_timeout, 1000);
            let keepalive = timeout(c.redis_keepalive_timeout, 60_000);
            let sentinel_eps = sentinels
                .iter()
                .map(|s| {
                    let mut ep = Endpoint::new(&s.host, s.port);
                    ep.username = c.sentinel_username.clone();
                    ep.password = c.sentinel_password.clone();
                    ep.timeout = read.max(connect);
                    ep.keepalive = keepalive;
                    ep
                })
                .collect();
            let mut ep = Endpoint::new("", 0);
            ep.username = c.redis_username.clone();
            ep.password = c.redis_password.clone();
            ep.database = c.redis_database.unwrap_or(0);
            ep.timeout = read.max(connect);
            ep.keepalive = keepalive;
            Ok(Some(Client::Sentinel(redis::Sentinel::shared(
                sentinel_eps,
                master,
                replica,
                ep,
            ))))
        }
        other => Err(invalid(NAME, format!("unknown policy {other}"))),
    }
}

impl LimitCount {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = crate::plugins::parse(NAME, conf)?;
        if !(200..=599).contains(&c.rejected_code) {
            return Err(invalid(NAME, "rejected_code must be 200 to 599"));
        }
        if c.rejected_msg.as_deref() == Some("") {
            return Err(invalid(NAME, "rejected_msg must not be empty"));
        }
        let window_type = match c.window_type.as_str() {
            "fixed" => WindowType::Fixed,
            "sliding" => WindowType::Sliding,
            other => return Err(invalid(NAME, format!("unknown window_type {other}"))),
        };
        let has_single = c.count.is_some() || c.time_window.is_some();
        let single_form = c.rules.is_none();
        let rules = match (&c.rules, &c.count, &c.time_window) {
            (Some(_), _, _) if has_single => {
                return Err(invalid(
                    NAME,
                    "count/time_window and rules cannot be specified at the same time",
                ))
            }
            (Some(_), _, _) if c.group.is_some() => {
                return Err(invalid(
                    NAME,
                    "group and rules cannot be specified at the same time",
                ))
            }
            (Some(rules), _, _) => {
                let mut seen = HashSet::new();
                let rules = rules
                    .iter()
                    .enumerate()
                    .map(|(i, r)| {
                        if !seen.insert(r.key.as_str()) {
                            return Err(invalid(
                                NAME,
                                format!("duplicate key '{}' in rules", r.key),
                            ));
                        }
                        Ok(Rule {
                            count: Amount::parse("count", &r.count)?,
                            window: Amount::parse("time_window", &r.time_window)?,
                            key: RuleKey::Template(Template::parse(&r.key)),
                            // the rule's position when not named
                            header_prefix: Some(
                                r.header_prefix
                                    .clone()
                                    .unwrap_or_else(|| (i + 1).to_string()),
                            ),
                        })
                    })
                    .collect::<Result<Vec<_>, _>>()?;
                rules
            }
            (None, Some(count), Some(window)) => {
                let key = match c.key_type.as_str() {
                    "constant" => RuleKey::Constant(c.key.clone()),
                    t => RuleKey::Single(LimitKey::parse(NAME, t, &c.key)?),
                };
                let rule = Rule {
                    count: Amount::parse("count", count)?,
                    window: Amount::parse("time_window", window)?,
                    key,
                    header_prefix: None,
                };
                vec![rule]
            }
            _ => return Err(invalid(NAME, "set either count and time_window, or rules")),
        };
        if c.policy != "local" && c.sync_interval != NO_DELAYED_SYNC {
            if c.sync_interval < 0.1 {
                return Err(invalid(
                    NAME,
                    "sync_interval should not be smaller than 0.1",
                ));
            }
            if let Some(Amount::Fixed(w)) = single_form.then(|| &rules[0].window) {
                if c.sync_interval >= *w as f64 {
                    return Err(invalid(
                        NAME,
                        "sync_interval should be smaller than time_window",
                    ));
                }
            }
        }
        let store = match redis_client(&c)? {
            Some(client) => Store::Redis(client),
            None => Store::Local(Arc::new(new_local())),
        };
        Ok(LimitCount {
            rules,
            window_type,
            prefix: c
                .group
                .as_ref()
                .map_or_else(String::new, |g| format!("{g}:")),
            group: c.group,
            rejected_code: c.rejected_code,
            rejected_msg: c.rejected_msg,
            allow_degradation: c.allow_degradation,
            show_headers: c.show_limit_quota_header,
            store,
            redis_prefix: REDIS_PREFIX,
            header_base: None,
        })
    }

    /// Counts in Redis under `plugin-<name>` instead of limit-count's keys.
    pub(crate) fn with_redis_prefix(mut self, prefix: &'static str) -> Self {
        self.redis_prefix = prefix;
        self
    }

    /// Names the limit, remaining and reset headers (instead of the plugin
    /// metadata's).
    pub(crate) fn with_headers(mut self, names: [String; 3]) -> Self {
        self.header_base = Some(names);
        self
    }

    /// APISIX's `limit_count.rate_limit(conf, ctx, name, cost, dry_run)`
    /// as other plugins call it before the request: a dry run counts
    /// nothing and refuses when less than `cost` is left. `headers` names
    /// the headers for this call.
    pub(crate) async fn check(
        &self,
        req: &RequestInfo<'_>,
        ctx: &mut PluginCtx,
        cost: u64,
        dry_run: bool,
        headers: Option<&[String; 3]>,
    ) -> Outcome {
        let applied = match self.applied(req, ctx) {
            Ok(a) => a,
            Err(o) => return o,
        };
        let commit = if dry_run { 0 } else { cost };
        for a in &applied {
            let taken = match &self.store {
                Store::Local(local) => {
                    Ok(local.take_fixed(&a.key, a.limit, a.window, commit, Instant::now()))
                }
                Store::Redis(client) => self.take_redis_cost(client, a, commit).await,
            };
            let taken = taken.map(|mut t| {
                if dry_run && t.allowed && t.remaining < cost as f64 {
                    t.allowed = false;
                }
                t
            });
            if let Some(o) = self.answer_with(a, taken, ctx, headers) {
                return o;
            }
        }
        Outcome::Continue
    }

    /// Counts `cost` after the response (APISIX's log phase): no headers,
    /// no answer; Redis is written in the background.
    pub(crate) fn commit(&self, req: &RequestInfo, ctx: &PluginCtx, cost: u64) {
        let Ok(applied) = self.applied(req, ctx) else {
            return;
        };
        let owned: Vec<Owned> = applied
            .iter()
            .map(|a| Owned {
                key: a.key.clone(),
                limit: a.limit,
                window: a.window,
            })
            .collect();
        match &self.store {
            Store::Local(local) => {
                for o in &owned {
                    local.take_fixed(&o.key, o.limit, o.window, cost, Instant::now());
                }
            }
            Store::Redis(client) => {
                let client = client.clone();
                let prefix = self.redis_prefix;
                tokio::spawn(async move {
                    for o in owned {
                        let key = format!("{prefix}:{KEY_VERSION}:{}", o.key);
                        let args = [o.limit.to_string(), o.window.to_string(), cost.to_string()];
                        if let Err(e) = client.eval(commit_script(), &key, &args).await {
                            log::error!("{prefix}: failed to commit {cost}: {e}");
                        }
                    }
                });
            }
        }
    }

    /// Shares the counters of `key` (see [`crate::plugins::state`]): who
    /// configured the plugin, and how. A group shares them by its name.
    pub fn shared(mut self, key: &str) -> Self {
        if let Some(group) = &self.group {
            if let Store::Local(_) = self.store {
                self.store = Store::Local(crate::plugins::state::shared(
                    &format!("{NAME}|group|{group}"),
                    new_local,
                ));
            }
            return self;
        }
        if let Store::Local(_) = self.store {
            self.store = Store::Local(crate::plugins::state::shared(key, new_local));
        }
        // the same on every gateway with the same configuration
        let mut h: u64 = 0xcbf29ce484222325;
        for b in key.bytes() {
            h ^= b as u64;
            h = h.wrapping_mul(0x100000001b3);
        }
        let owner = key.split('|').next().unwrap_or("");
        self.prefix = format!("{owner}:{h:016x}:");
        self
    }

    /// The rules that apply to this request, or the answer when they
    /// cannot be resolved.
    fn applied(&self, req: &RequestInfo, ctx: &PluginCtx) -> Result<Vec<Applied<'_>>, Outcome> {
        let mut out = Vec::with_capacity(self.rules.len());
        for rule in &self.rules {
            let key = match &rule.key {
                RuleKey::Single(k) => k.resolve(req, ctx),
                RuleKey::Constant(k) => k.clone(),
                RuleKey::Template(t) => {
                    let (key, n) = t.resolve_req(req, ctx);
                    if n == 0 {
                        continue;
                    }
                    key
                }
            };
            let amounts = rule
                .count
                .resolve(req, ctx)
                .and_then(|l| Ok((l, rule.window.resolve(req, ctx)?)));
            match amounts {
                Ok((limit, window)) => out.push(Applied {
                    rule,
                    limit,
                    window,
                    key: format!("{}{key}", self.prefix),
                }),
                Err(e) => {
                    log::error!("{NAME}: failed to get rate limit rules: {e}");
                    return Err(self.degrade(Reply::status_page(500)));
                }
            }
        }
        if out.is_empty() {
            log::error!("{NAME}: no rate limit rule applies");
            return Err(self.degrade(Reply::status_page(500)));
        }
        Ok(out)
    }

    fn degrade(&self, reply: Reply) -> Outcome {
        if self.allow_degradation {
            Outcome::Continue
        } else {
            Outcome::Reply(reply)
        }
    }

    /// Applies a counter's answer: `Some` ends the request.
    fn answer(
        &self,
        a: &Applied,
        taken: Result<Taken, String>,
        ctx: &mut PluginCtx,
    ) -> Option<Outcome> {
        self.answer_with(a, taken, ctx, None)
    }

    fn answer_with(
        &self,
        a: &Applied,
        taken: Result<Taken, String>,
        ctx: &mut PluginCtx,
        headers: Option<&[String; 3]>,
    ) -> Option<Outcome> {
        let taken = match taken {
            Ok(t) => t,
            Err(e) => {
                log::error!("{NAME}: failed to limit count: {e}");
                return match self.degrade(Reply::error(500, "failed to limit count")) {
                    Outcome::Continue => None,
                    o => Some(o),
                };
            }
        };
        if self.show_headers {
            let [limit, remaining, reset] = match headers.or(self.header_base.as_ref()) {
                Some(base) => with_prefix(base, a.rule.header_prefix.as_deref()),
                None => header_names(ctx, a.rule.header_prefix.as_deref()),
            };
            let reset_value = lua_number((taken.reset * 100.0).floor() / 100.0);
            let remaining_value = if taken.allowed {
                lua_number(taken.remaining)
            } else {
                "0".into()
            };
            for (name, value) in [
                (limit, a.limit.to_string()),
                (remaining, remaining_value),
                (reset, reset_value),
            ] {
                ctx.response_headers
                    .retain(|(k, _)| !k.eq_ignore_ascii_case(&name));
                ctx.response_headers.push((name, value));
            }
        }
        if taken.allowed {
            return None;
        }
        Some(Outcome::Reply(match &self.rejected_msg {
            Some(m) => Reply::error(self.rejected_code, m),
            None => Reply::status_page(self.rejected_code),
        }))
    }

    fn take_local(&self, local: &Local, a: &Applied) -> Taken {
        let now = Instant::now();
        match self.window_type {
            WindowType::Fixed => local.take_fixed(&a.key, a.limit, a.window, 1, now),
            WindowType::Sliding => {
                local.take_sliding(&a.key, a.limit, a.window, 1, wall_clock(), now)
            }
        }
    }

    async fn take_redis(&self, client: &Client, a: &Applied<'_>) -> Result<Taken, String> {
        match self.window_type {
            WindowType::Fixed => self.take_redis_cost(client, a, 1).await,
            WindowType::Sliding => self.take_redis_sliding(client, a).await,
        }
    }

    /// The fixed window in Redis, counting `cost`.
    async fn take_redis_cost(
        &self,
        client: &Client,
        a: &Applied<'_>,
        cost: u64,
    ) -> Result<Taken, String> {
        let key = format!("{}:{KEY_VERSION}:{}", self.redis_prefix, a.key);
        let args = [a.limit.to_string(), a.window.to_string(), cost.to_string()];
        let v = client
            .eval(commit_script(), &key, &args)
            .await
            .map_err(|e| e.to_string())?;
        let (count, ttl) = match &v {
            redis::Value::Array(r) if r.len() == 2 => (r[0].as_i64(), r[1].as_i64()),
            _ => (None, None),
        };
        let (Some(count), Some(ttl)) = (count, ttl) else {
            return Err(format!("unexpected reply {v:?}"));
        };
        let remaining = a.limit as i64 - count;
        Ok(Taken {
            allowed: remaining >= 0,
            remaining: remaining.max(0) as f64,
            reset: ttl as f64 / 1000.0,
        })
    }

    async fn take_redis_sliding(&self, client: &Client, a: &Applied<'_>) -> Result<Taken, String> {
        let base = format!("{}:{}", self.redis_prefix, a.key);
        let (current, last, remaining_time) = sliding_keys(&base, a.window, wall_clock());
        let last_count = match client.get(&last).await.map_err(|e| e.to_string())? {
            redis::Value::Nil => 0,
            v => v.as_i64().unwrap_or(0).max(0) as u64,
        };
        let args = [
            "1".to_string(),
            a.limit.to_string(),
            a.window.to_string(),
            lua_number(remaining_time),
            (a.window * 2).to_string(),
            last_count.to_string(),
        ];
        let v = client
            .eval(check_incr_script(), &current, &args)
            .await
            .map_err(|e| e.to_string())?;
        let r = match &v {
            redis::Value::Array(r) if r.len() == 3 => [r[0].as_i64(), r[1].as_i64(), r[2].as_i64()],
            _ => [None; 3],
        };
        let [Some(accepted), Some(count), Some(last)] = r else {
            return Err(format!("unexpected reply {v:?}"));
        };
        Ok(sliding_taken(
            accepted == 1,
            count.max(0) as u64,
            last.max(0) as u64,
            a.limit,
            a.window,
            remaining_time,
        ))
    }

    async fn check_redis(
        &self,
        client: &Client,
        req: &RequestInfo<'_>,
        ctx: &mut PluginCtx,
    ) -> Outcome {
        let applied = match self.applied(req, ctx) {
            Ok(a) => a,
            Err(o) => return o,
        };
        for a in &applied {
            let taken = self.take_redis(client, a).await;
            if let Some(o) = self.answer(a, taken, ctx) {
                return o;
            }
        }
        Outcome::Continue
    }
}

fn wall_clock() -> f64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0.0, |d| d.as_secs_f64())
}

/// Header names with a rule's prefix before `RateLimit-`.
fn with_prefix(base: &[String; 3], prefix: Option<&str>) -> [String; 3] {
    base.clone().map(|b| match prefix {
        Some(p) => b.replacen("RateLimit-", &format!("{p}-RateLimit-"), 1),
        None => b,
    })
}

/// The names of the limit, remaining and reset headers: the plugin
/// metadata's, with a rule's prefix before `RateLimit-`.
fn header_names(ctx: &PluginCtx, prefix: Option<&str>) -> [String; 3] {
    let meta = ctx.plugin_metadata.get(NAME);
    let name = |field: &str, default: &str| {
        let base = meta
            .and_then(|m| m.get(field))
            .and_then(Value::as_str)
            .unwrap_or(default);
        match prefix {
            Some(p) => base.replacen("RateLimit-", &format!("{p}-RateLimit-"), 1),
            None => base.to_string(),
        }
    };
    [
        name("limit_header", "X-RateLimit-Limit"),
        name("remaining_header", "X-RateLimit-Remaining"),
        name("reset_header", "X-RateLimit-Reset"),
    ]
}

impl Plugin for LimitCount {
    fn name(&self) -> &'static str {
        NAME
    }

    fn priority(&self) -> i32 {
        1002
    }

    fn is_io(&self) -> bool {
        matches!(self.store, Store::Redis(_))
    }

    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _consumers: &Consumers) -> Outcome {
        let Store::Local(local) = &self.store else {
            return Outcome::Continue;
        };
        let applied = match self.applied(req, ctx) {
            Ok(a) => a,
            Err(o) => return o,
        };
        for a in &applied {
            let taken = self.take_local(local, a);
            if let Some(o) = self.answer(a, Ok(taken), ctx) {
                return o;
            }
        }
        Outcome::Continue
    }

    fn access_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
        consumers: &'a Consumers,
    ) -> IoFuture<'a> {
        Box::pin(async move {
            match &self.store {
                Store::Redis(client) => self.check_redis(client, req, ctx).await,
                Store::Local(_) => self.access(req, ctx, consumers),
            }
        })
    }
}

#[cfg(test)]
impl LimitCount {
    fn stored(&self) -> usize {
        match &self.store {
            Store::Local(l) => l.fixed.iter().map(|s| lock(s).len()).sum(),
            Store::Redis(_) => 0,
        }
    }

    fn local(&self) -> &Local {
        match &self.store {
            Store::Local(l) => l,
            Store::Redis(_) => panic!("not local"),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, Req};
    use crate::redis::fake::{bulk, server};
    use serde_json::json;

    fn plugin(conf: Value) -> LimitCount {
        LimitCount::from_conf(&conf).unwrap()
    }

    fn header<'a>(ctx: &'a PluginCtx, name: &str) -> Option<&'a str> {
        ctx.response_headers
            .iter()
            .find(|(k, _)| k == name)
            .map(|(_, v)| v.as_str())
    }

    fn run(p: &LimitCount, req: &Req) -> (Outcome, PluginCtx) {
        let mut ctx = PluginCtx::default();
        let c = Consumers::default();
        let out = if p.is_io() {
            block_on(p.access_io(&req.info(), &mut ctx, &c))
        } else {
            p.access(&req.info(), &mut ctx, &c)
        };
        (out, ctx)
    }

    fn status(o: &Outcome) -> u16 {
        match o {
            Outcome::Continue => 0,
            Outcome::Reply(r) => r.status,
        }
    }

    #[test]
    fn allows_up_to_count_then_rejects_with_configured_code() {
        let p = plugin(json!({"count": 2, "time_window": 60, "rejected_code": 429}));
        for remaining in ["1", "0"] {
            let (out, ctx) = run(&p, &Req::get("/"));
            assert_eq!(out, Outcome::Continue);
            assert_eq!(header(&ctx, "X-RateLimit-Limit"), Some("2"));
            assert_eq!(header(&ctx, "X-RateLimit-Remaining"), Some(remaining));
            let reset: f64 = header(&ctx, "X-RateLimit-Reset").unwrap().parse().unwrap();
            assert!(reset > 59.0 && reset <= 60.0, "{reset}");
        }
        let (out, ctx) = run(&p, &Req::get("/"));
        assert_eq!(status(&out), 429);
        assert_eq!(header(&ctx, "X-RateLimit-Remaining"), Some("0"));
    }

    #[test]
    fn rejected_msg_is_an_error_msg_body_and_503_the_default() {
        let p = plugin(json!({"count": 1, "time_window": 60, "rejected_msg": "slow down"}));
        run(&p, &Req::get("/"));
        let (out, _) = run(&p, &Req::get("/"));
        assert_eq!(out, Outcome::Reply(Reply::error(503, "slow down")));
        let p = plugin(json!({"count": 1, "time_window": 60}));
        run(&p, &Req::get("/"));
        assert_eq!(
            run(&p, &Req::get("/")).0,
            Outcome::Reply(Reply::status_page(503))
        );
    }

    #[test]
    fn counts_each_remote_address_separately() {
        let p = plugin(json!({"count": 1, "time_window": 60}));
        assert_eq!(
            run(&p, &Req::get("/").with_ip("1.1.1.1")).0,
            Outcome::Continue
        );
        assert_eq!(
            run(&p, &Req::get("/").with_ip("2.2.2.2")).0,
            Outcome::Continue
        );
        assert_eq!(status(&run(&p, &Req::get("/").with_ip("1.1.1.1")).0), 503);
    }

    #[test]
    fn counts_by_consumer_name() {
        let p = plugin(json!({"count": 1, "time_window": 60, "key": "consumer_name"}));
        let mut c = Consumers::default();
        let mut alice = PluginCtx {
            consumer: Some(c.add("alice")),
            ..Default::default()
        };
        let mut bob = PluginCtx {
            consumer: Some(c.add("bob")),
            ..Default::default()
        };
        let req = Req::get("/").with_ip("1.1.1.1");
        assert_eq!(p.access(&req.info(), &mut alice, &c), Outcome::Continue);
        assert_eq!(p.access(&req.info(), &mut bob, &c), Outcome::Continue);
        assert!(matches!(
            p.access(&req.info(), &mut alice, &c),
            Outcome::Reply(_)
        ));
    }

    #[test]
    fn keys_by_any_variable_falling_back_to_the_client_address() {
        let p = plugin(json!({"count": 1, "time_window": 60, "key": "http_x_api_key"}));
        let a = Req::get("/").header("x-api-key", "a").with_ip("1.1.1.1");
        let b = Req::get("/").header("x-api-key", "b").with_ip("1.1.1.1");
        assert_eq!(run(&p, &a).0, Outcome::Continue);
        assert_eq!(run(&p, &b).0, Outcome::Continue);
        assert_eq!(status(&run(&p, &a).0), 503);
        // no header: the client address is the key
        assert_eq!(
            run(&p, &Req::get("/").with_ip("9.9.9.9")).0,
            Outcome::Continue
        );
        assert_eq!(status(&run(&p, &Req::get("/").with_ip("9.9.9.9")).0), 503);
    }

    #[test]
    fn keys_by_combinations_and_constants() {
        let p = plugin(
            json!({"count": 1, "time_window": 60, "key_type": "var_combination",
            "key": "$http_x_tenant:$arg_plan"}),
        );
        let r = |t: &str, plan: &str| {
            Req::get(&format!("/?plan={plan}"))
                .header("x-tenant", t)
                .with_ip("1.1.1.1")
        };
        assert_eq!(run(&p, &r("t1", "gold")).0, Outcome::Continue);
        assert_eq!(run(&p, &r("t1", "free")).0, Outcome::Continue);
        assert_eq!(status(&run(&p, &r("t1", "gold")).0), 503);

        let p = plugin(
            json!({"count": 1, "time_window": 60, "key_type": "constant",
            "key": "everyone"}),
        );
        assert_eq!(
            run(&p, &Req::get("/").with_ip("1.1.1.1")).0,
            Outcome::Continue
        );
        assert_eq!(status(&run(&p, &Req::get("/").with_ip("2.2.2.2")).0), 503);
    }

    #[test]
    fn rules_apply_in_order_with_prefixed_headers() {
        let p = plugin(json!({"rules": [
            {"count": 3, "time_window": 60, "key": "$http_x_user"},
            {"count": 1, "time_window": 10, "key": "$http_x_user:$http_x_burst",
             "header_prefix": "burst"},
            {"count": 5, "time_window": 60, "key": "$http_x_absent"}]}));
        let req = Req::get("/").header("x-user", "u").header("x-burst", "b");
        let (out, ctx) = run(&p, &req);
        assert_eq!(out, Outcome::Continue);
        assert_eq!(header(&ctx, "X-1-RateLimit-Limit"), Some("3"));
        assert_eq!(header(&ctx, "X-1-RateLimit-Remaining"), Some("2"));
        assert_eq!(header(&ctx, "X-burst-RateLimit-Limit"), Some("1"));
        // the rule whose variable has no value does not apply
        assert_eq!(header(&ctx, "X-3-RateLimit-Limit"), None);
        let (out, ctx) = run(&p, &req);
        assert_eq!(status(&out), 503);
        assert_eq!(header(&ctx, "X-1-RateLimit-Remaining"), Some("1"));
        assert_eq!(header(&ctx, "X-burst-RateLimit-Remaining"), Some("0"));
        // no rule applies: an error, unless degraded
        assert_eq!(
            run(&p, &Req::get("/")).0,
            Outcome::Reply(Reply::status_page(500))
        );
    }

    #[test]
    fn count_and_window_may_come_from_the_request() {
        let p = plugin(json!({"count": "$http_x_quota", "time_window": 60,
            "key": "http_x_user"}));
        let req = |q: &str| Req::get("/").header("x-user", "u").header("x-quota", q);
        let (out, ctx) = run(&p, &req("2"));
        assert_eq!(out, Outcome::Continue);
        assert_eq!(header(&ctx, "X-RateLimit-Limit"), Some("2"));
        for bad in ["0", "1.5", "lots", "9007199254740993"] {
            assert_eq!(
                run(&p, &req(bad)).0,
                Outcome::Reply(Reply::status_page(500)),
                "{bad}"
            );
        }
        let p = plugin(json!({"count": "$http_x_quota", "time_window": 60,
            "allow_degradation": true}));
        assert_eq!(run(&p, &Req::get("/")).0, Outcome::Continue);
    }

    #[test]
    fn a_group_shares_its_counter() {
        let conf = json!({"count": 1, "time_window": 60, "group": "g-shared"});
        let a = plugin(conf.clone()).shared("route:a|limit-count|x");
        let b = plugin(conf).shared("route:b|limit-count|y");
        assert_eq!(run(&a, &Req::get("/")).0, Outcome::Continue);
        assert_eq!(status(&run(&b, &Req::get("/")).0), 503);
        // others count apart
        let c = plugin(json!({"count": 1, "time_window": 60})).shared("route:c|limit-count|z");
        assert_eq!(run(&c, &Req::get("/")).0, Outcome::Continue);
    }

    #[test]
    fn header_names_come_from_the_plugin_metadata() {
        let p = plugin(json!({"count": 2, "time_window": 60}));
        let mut meta = HashMap::new();
        meta.insert(
            NAME.to_string(),
            json!({"limit_header": "X-Quota-Limit", "remaining_header": "X-Quota-Left",
                   "reset_header": "X-Quota-Reset"}),
        );
        let mut ctx = PluginCtx {
            plugin_metadata: Arc::new(meta),
            ..Default::default()
        };
        p.access(&Req::get("/").info(), &mut ctx, &Consumers::default());
        assert_eq!(header(&ctx, "X-Quota-Limit"), Some("2"));
        assert_eq!(header(&ctx, "X-Quota-Left"), Some("1"));
        assert!(header(&ctx, "X-Quota-Reset").is_some());
        assert_eq!(header(&ctx, "X-RateLimit-Limit"), None);

        let p = plugin(json!({"count": 2, "time_window": 60, "show_limit_quota_header": false}));
        assert!(run(&p, &Req::get("/")).1.response_headers.is_empty());
    }

    #[test]
    fn fixed_window_resets_after_time_window() {
        let p = plugin(json!({"count": 1, "time_window": 10}));
        let l = p.local();
        let t0 = Instant::now();
        assert!(l.take_fixed("k", 1, 10, 1, t0).allowed);
        let t = l.take_fixed("k", 1, 10, 1, t0 + Duration::from_secs(9));
        assert!(!t.allowed);
        assert_eq!(t.reset, 1.0);
        let t = l.take_fixed("k", 1, 10, 1, t0 + Duration::from_secs(10));
        assert!(t.allowed);
        assert_eq!(t.remaining, 0.0);
    }

    #[test]
    fn sliding_window_weighs_the_previous_window() {
        let p = plugin(json!({"count": 10, "time_window": 10, "window_type": "sliding"}));
        let l = p.local();
        let now = Instant::now();
        // 10 requests late in window 100 (t = 1009)
        for i in 0..10 {
            let t = l.take_sliding("k", 10, 10, 1, 1009.0, now);
            assert!(t.allowed, "request {i}");
        }
        assert!(!l.take_sliding("k", 10, 10, 1, 1009.5, now).allowed);
        // 2.5 s into the next window, 75% of the previous one still counts:
        // 7.5 estimated, three more requests fit
        let t = l.take_sliding("k", 10, 10, 1, 1012.5, now);
        assert!(t.allowed);
        assert_eq!(t.remaining, 1.0);
        assert_eq!(t.reset, 7.5);
        assert!(l.take_sliding("k", 10, 10, 1, 1012.5, now).allowed);
        assert!(l.take_sliding("k", 10, 10, 1, 1012.5, now).allowed);
        let refused = l.take_sliding("k", 10, 10, 1, 1012.5, now);
        assert!(!refused.allowed);
        // the delay until the estimate drops below the limit
        assert_eq!(refused.reset, 0.5);
    }

    #[test]
    fn expired_windows_are_forgotten() {
        let p = plugin(json!({"count": 5, "time_window": 1}));
        let l = p.local();
        let t0 = Instant::now();
        for i in 0..500 {
            l.take_fixed(&format!("k{i}"), 5, 1, 1, t0);
        }
        assert_eq!(p.stored(), 500);
        l.take_fixed("late", 5, 1, 1, t0 + Duration::from_secs(3));
        assert_eq!(p.stored(), 1);
    }

    #[test]
    fn configuration_errors() {
        let bad = [
            json!({"count": 0, "time_window": 1}),
            json!({"count": 1}),
            json!({"count": 1, "time_window": 1, "rules": []}),
            json!({"group": "g", "rules": [{"count": 1, "time_window": 1, "key": "k"}]}),
            json!({"rules": [{"count": 1, "time_window": 1, "key": "k"},
                             {"count": 2, "time_window": 1, "key": "k"}]}),
            json!({"count": 1, "time_window": 1, "key_type": "header"}),
            json!({"count": 1, "time_window": 1, "window_type": "rolling"}),
            json!({"count": 1, "time_window": 1, "policy": "memcached"}),
            json!({"count": 1, "time_window": 1, "policy": "redis"}),
            json!({"count": 1, "time_window": 1, "policy": "redis-cluster",
                   "redis_cluster_nodes": ["127.0.0.1:7000"]}),
            json!({"count": 1, "time_window": 1, "policy": "redis-sentinel",
                   "redis_sentinels": [{"host": "s1", "port": 26379}]}),
            json!({"count": 1, "time_window": 10, "policy": "redis", "redis_host": "r1",
                   "sync_interval": 0.05}),
            json!({"count": 1, "time_window": 10, "policy": "redis", "redis_host": "r1",
                   "sync_interval": 10}),
            json!({"count": 1, "time_window": 1, "rejected_code": 600}),
        ];
        for conf in bad {
            assert!(
                matches!(LimitCount::from_conf(&conf), Err(BuildError::Invalid(_))),
                "{conf}"
            );
        }
        // accepted, counted at once
        plugin(
            json!({"count": 1, "time_window": 10, "policy": "redis", "redis_host": "r1",
                      "sync_interval": 1}),
        );
    }

    /// A Redis that runs the fixed-window script on a map.
    fn fake_redis() -> (String, u16, crate::redis::fake::Seen) {
        let counts: Mutex<HashMap<String, i64>> = Mutex::default();
        server(move |c| match c[0].as_str() {
            "EVALSHA" => "-NOSCRIPT No matching script.\r\n".into(),
            "EVAL" => {
                let mut counts = counts.lock().unwrap();
                let n = counts.entry(c[3].clone()).or_insert(0);
                *n += c[6].parse::<i64>().unwrap();
                let window: i64 = c[5].parse().unwrap();
                format!("*2\r\n:{n}\r\n:{}\r\n", window * 1000 - 500)
            }
            _ => "-ERR unknown command\r\n".into(),
        })
    }

    #[test]
    fn redis_policy_counts_in_redis() {
        let (host, port, seen) = fake_redis();
        let p = plugin(json!({"count": 2, "time_window": 60, "policy": "redis",
            "redis_host": host, "redis_port": port, "key": "http_x_user"}))
        .shared("route:r1|limit-count|{}");
        let req = Req::get("/").header("x-user", "ann");
        let (out, ctx) = run(&p, &req);
        assert_eq!(out, Outcome::Continue);
        assert_eq!(header(&ctx, "X-RateLimit-Remaining"), Some("1"));
        assert_eq!(header(&ctx, "X-RateLimit-Reset"), Some("59.5"));
        run(&p, &req);
        let (out, ctx) = run(&p, &req);
        assert_eq!(status(&out), 503);
        assert_eq!(header(&ctx, "X-RateLimit-Remaining"), Some("0"));
        let seen = seen.lock().unwrap();
        let key = &seen[1][3];
        assert!(
            key.starts_with("plugin-limit-count:v1:route:r1:") && key.ends_with(":ann"),
            "{key}"
        );
        assert_eq!(seen[1][4..], ["2", "60", "1"]);
    }

    #[test]
    fn redis_groups_share_one_key() {
        let (host, port, seen) = fake_redis();
        let conf = json!({"count": 1, "time_window": 60, "policy": "redis",
            "redis_host": host, "redis_port": port, "group": "team"});
        let a = plugin(conf.clone()).shared("route:a|limit-count|1");
        let b = plugin(conf).shared("route:b|limit-count|2");
        assert_eq!(
            run(&a, &Req::get("/").with_ip("1.2.3.4")).0,
            Outcome::Continue
        );
        assert_eq!(status(&run(&b, &Req::get("/").with_ip("1.2.3.4")).0), 503);
        assert_eq!(
            seen.lock().unwrap()[1][3],
            "plugin-limit-count:v1:team:1.2.3.4"
        );
    }

    #[test]
    fn unreachable_redis_fails_or_degrades() {
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        drop(listener);
        let conf = json!({"count": 1, "time_window": 60, "policy": "redis",
            "redis_host": "127.0.0.1", "redis_port": port, "redis_timeout": 200});
        let p = plugin(conf.clone());
        assert_eq!(
            run(&p, &Req::get("/")).0,
            Outcome::Reply(Reply::error(500, "failed to limit count"))
        );
        let mut conf = conf;
        conf["allow_degradation"] = json!(true);
        let (out, ctx) = run(&plugin(conf), &Req::get("/"));
        assert_eq!(out, Outcome::Continue);
        assert!(ctx.response_headers.is_empty());
    }

    #[test]
    fn redis_sliding_window_reads_the_previous_window() {
        let (host, port, seen) = server(|c| match c[0].as_str() {
            "GET" => bulk("4"),
            "EVALSHA" => "*3\r\n:1\r\n:3\r\n:4\r\n".into(),
            _ => "-ERR\r\n".into(),
        });
        let p = plugin(
            json!({"count": 10, "time_window": 10, "window_type": "sliding",
            "policy": "redis", "redis_host": host, "redis_port": port, "key_type": "constant",
            "key": "all"}),
        )
        .shared("route:s|limit-count|{}");
        let (out, ctx) = run(&p, &Req::get("/"));
        assert_eq!(out, Outcome::Continue);
        let remaining: f64 = header(&ctx, "X-RateLimit-Remaining")
            .unwrap()
            .parse()
            .unwrap();
        assert!((3.0..=7.0).contains(&remaining), "{remaining}");
        let seen = seen.lock().unwrap();
        assert!(seen[0][1].starts_with("plugin-limit-count:route:s:"));
        assert!(seen[0][1].ends_with(".counter"));
        assert_eq!(seen[1][0], "EVALSHA");
        assert_eq!(seen[1][4..7], ["1", "10", "10"]);
        assert_eq!(seen[1][9], "4");
    }
}
