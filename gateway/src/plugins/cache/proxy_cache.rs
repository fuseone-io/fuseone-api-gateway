// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! proxy-cache: keeps upstream answers and serves them again, as APISIX's
//! plugin of the same name, with both its strategies:
//!
//! - `memory`: APISIX's own Lua cache (`memory_handler.lua`): the client's
//!   Cache-Control is honored when `cache_control` is set, answers vary on
//!   their Vary headers, PURGE clears every variant, and hits carry `Age`.
//! - `disk`: nginx's `proxy_cache`, which APISIX drives with variables: the
//!   upstream says how long an answer stays fresh (X-Accel-Expires,
//!   Cache-Control, Expires, or the zone's `cache_ttl`), answers that set
//!   cookies or `Vary: *` are not kept, and HEAD is fetched as GET so the
//!   answer can serve GET too.
//!
//! Both tell the client what happened in `Apisix-Cache-Status` (MISS, HIT,
//! EXPIRED, STALE, BYPASS), the header APISIX clients already read.

use super::disk::{self, Cached};
use super::memory::{self, Get, Item, VaryIndex};
use super::{now, zones, Entry, Zone};
use crate::plugins::{
    invalid, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
    ResponseHeader,
};
use crate::vars;
use bytes::Bytes;
use schemars::JsonSchema;
use serde::Deserialize;
use std::collections::HashMap;
use std::sync::Arc;

pub const NAME: &str = "proxy-cache";
const STATUS_HEADER: &str = "Apisix-Cache-Status";
const MAX_VARIANTS: usize = 64;

/// Headers never stored or served from the memory strategy.
const HOP_BY_HOP: &[&str] = &[
    "connection",
    "keep-alive",
    "proxy-authenticate",
    "proxy-authorization",
    "te",
    "trailers",
    "transfer-encoding",
    "upgrade",
    "content-length",
    "apisix-cache-status",
];

/// The configuration's JSON Schema.
pub(crate) fn schema() -> serde_json::Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, Debug, Clone, JsonSchema)]
#[serde(default)]
struct Conf {
    max_resp_body_size: u64,
    #[schemars(length(min = 1, max = 100))]
    cache_zone: String,
    #[schemars(extend("enum" = ["disk", "memory"]))]
    cache_strategy: String,
    cache_key: Vec<String>,
    cache_http_status: Vec<i64>,
    cache_method: Vec<String>,
    hide_cache_headers: bool,
    cache_control: bool,
    cache_bypass: Option<Vec<String>>,
    no_cache: Option<Vec<String>>,
    cache_ttl: i64,
    consumer_isolation: bool,
    cache_set_cookie: bool,
}

impl Default for Conf {
    fn default() -> Self {
        Conf {
            max_resp_body_size: 64 << 20,
            cache_zone: "disk_cache_one".into(),
            cache_strategy: "disk".into(),
            cache_key: vec!["$host".into(), "$request_uri".into()],
            cache_http_status: vec![200, 301, 404],
            cache_method: vec!["GET".into(), "HEAD".into()],
            hide_cache_headers: false,
            cache_control: false,
            cache_bypass: None,
            no_cache: None,
            cache_ttl: 300,
            consumer_isolation: true,
            cache_set_cookie: false,
        }
    }
}

/// What the request learned, for the response phases.
pub struct State {
    disk: bool,
    /// The cache key (APISIX's `upstream_cache_key`).
    key: String,
    hit: bool,
    /// The answer may be stored (memory: `ctx.cache` is set; disk: nginx
    /// looked the key up or bypassed it).
    store: bool,
    /// disk: `$upstream_cache_status`, sent in the header filter.
    status: Option<&'static str>,
    /// What the header filter decided to keep.
    ttl: f64,
    headers: Vec<(String, String)>,
    vary: Vec<String>,
    status_code: u16,
    /// disk: the upstream's answer headers (or the cached ones, on a hit).
    upstream: Option<Vec<(String, String)>>,
    buf: Vec<u8>,
    limit: usize,
    oversized: bool,
    /// disk: where the answer goes, and whether its write was announced
    /// when the upstream's body ended (`upstream_ended`).
    zone: Option<Arc<disk::Store>>,
    announced: bool,
}

impl State {
    fn new(disk: bool, key: String, limit: usize) -> Self {
        State {
            disk,
            key,
            hit: false,
            store: false,
            status: None,
            ttl: 0.0,
            headers: Vec::new(),
            vary: Vec::new(),
            status_code: 0,
            upstream: None,
            buf: Vec::new(),
            limit,
            oversized: false,
            zone: None,
            announced: false,
        }
    }

    fn keep(&mut self, chunk: &[u8]) {
        if !self.store || self.hit || self.oversized || chunk.is_empty() {
            return;
        }
        self.buf.extend_from_slice(chunk);
        if self.buf.len() >= self.limit {
            self.buf = Vec::new();
            self.oversized = true;
        }
    }
}

/// Keeps a copy of the answer as the client gets it (memory strategy).
pub fn capture(ctx: &mut PluginCtx, chunk: &[u8]) {
    if let Some(s) = ctx.proxy_cache.as_mut().filter(|s| !s.disk) {
        s.keep(chunk);
    }
}

/// Keeps a copy of the answer as the upstream sent it (disk strategy:
/// nginx stores what it receives, before the body filters).
pub fn capture_upstream(ctx: &mut PluginCtx, chunk: &[u8]) {
    if let Some(s) = ctx.proxy_cache.as_mut().filter(|s| s.disk) {
        s.keep(chunk);
    }
}

/// The upstream's body ended (disk strategy): from here, before the client
/// has the end of the answer, a request for the key waits for its file, as
/// nginx has the file in place when the answer ends.
pub fn upstream_ended(ctx: &mut PluginCtx) {
    let Some(s) = ctx.proxy_cache.as_mut().filter(|s| s.disk) else {
        return;
    };
    if s.store && !s.hit && !s.oversized && !s.announced {
        if let Some(d) = &s.zone {
            d.begin_write(&s.key);
            s.announced = true;
        }
    }
}

/// Notes the upstream's answer headers, before any plugin changes them.
pub fn upstream_response(ctx: &mut PluginCtx, resp: &ResponseHeader) {
    if let Some(s) = ctx.proxy_cache.as_mut().filter(|s| s.disk && !s.hit) {
        s.status_code = resp.status.as_u16();
        s.upstream = Some(header_list(resp));
    }
}

fn header_list(resp: &ResponseHeader) -> Vec<(String, String)> {
    resp.headers
        .iter()
        .filter_map(|(k, v)| Some((k.as_str().to_string(), v.to_str().ok()?.to_string())))
        .collect()
}

fn first<'a>(h: &'a [(String, String)], name: &str) -> Option<&'a str> {
    h.iter().find(|(k, _)| k == name).map(|(_, v)| v.as_str())
}

fn joined(h: &[(String, String)], name: &str) -> Option<String> {
    let all: Vec<&str> = h
        .iter()
        .filter(|(k, _)| k == name)
        .map(|(_, v)| v.as_str())
        .collect();
    (!all.is_empty()).then(|| all.join(", "))
}

/// A Cache-Control directive's value.
#[derive(Debug, Clone, PartialEq)]
enum Dir {
    Flag,
    Num(f64),
    Str(String),
}

/// Cache-Control directives, as `parse_directive_header` reads them: names
/// lowercased (with the spaces before `=` kept), numbers as numbers.
fn directives(h: Option<&str>) -> HashMap<String, Dir> {
    let mut out = HashMap::new();
    for part in h.unwrap_or("").split(',') {
        let part = part.trim_start();
        if part.is_empty() {
            continue;
        }
        let (name, value) = match part.split_once('=') {
            Some((n, v)) if !v.is_empty() && !n.is_empty() => {
                let v = match v.trim().parse::<f64>() {
                    Ok(n) => Dir::Num(n),
                    Err(_) => Dir::Str(v.to_string()),
                };
                (n, v)
            }
            Some((n, _)) if !n.is_empty() => (n, Dir::Flag),
            Some(_) => continue,
            None => (part, Dir::Flag),
        };
        out.insert(name.to_lowercase(), value);
    }
    out
}

fn num(cc: &HashMap<String, Dir>, name: &str) -> Option<f64> {
    match cc.get(name)? {
        Dir::Num(n) => Some(*n),
        _ => None,
    }
}

/// Vary header names, sorted and lowercased; `None` for `*`.
fn vary_list(v: Option<&str>) -> Option<Vec<String>> {
    let mut out = Vec::new();
    for h in v.unwrap_or("").split(',') {
        let h = h.trim();
        if h == "*" {
            return None;
        }
        if !h.is_empty() {
            out.push(h.to_lowercase());
        }
    }
    out.sort();
    Some(out)
}

/// The request's values for the Vary headers, hashed.
fn signature(vary: &[String], req: &RequestInfo, ctx: &PluginCtx) -> String {
    if vary.is_empty() {
        return String::new();
    }
    let values: Vec<String> = vary
        .iter()
        .map(|h| {
            vars::get(&format!("http_{}", h.replace('-', "_")), req, ctx)
                .map(|v| v.into_owned())
                .unwrap_or_default()
        })
        .collect();
    disk::md5_hex(&values.join("\0"))
}

fn entry_key(base: &str) -> String {
    format!("{}:{base}", base.len())
}

fn variant_key(base: &str, sig: &str) -> String {
    format!("{}::{sig}", entry_key(base))
}

fn index_key(base: &str) -> String {
    format!("{}::__vary", entry_key(base))
}

/// The disk file of one variant of a key.
fn disk_variant_key(base: &str, sig: &str) -> String {
    format!("{base}\0vary\0{sig}")
}

pub(super) fn purge_all_variants(m: &memory::Store, base: &str) {
    if let Some(i) = m.get_stale(&index_key(base)) {
        if let Item::Index(i) = &*i {
            for sig in &i.variants {
                m.purge(&variant_key(base, sig));
            }
        }
    }
    m.purge(&index_key(base));
    m.purge(&entry_key(base));
}

fn update_vary_index(m: &memory::Store, base: &str, vary: &[String], sig: &str, ttl: f64) {
    let current = m.get_stale(&index_key(base));
    let variants = match current.as_deref() {
        Some(Item::Index(i)) if i.vary == vary => {
            let mut variants = i.variants.clone();
            if !variants.iter().any(|s| s == sig) {
                while variants.len() >= MAX_VARIANTS {
                    let evicted = variants.remove(0);
                    m.purge(&variant_key(base, &evicted));
                }
                variants.push(sig.to_string());
            }
            variants
        }
        other => {
            if let Some(Item::Index(i)) = other {
                for s in &i.variants {
                    m.purge(&variant_key(base, s));
                }
            }
            vec![sig.to_string()]
        }
    };
    let index = Item::Index(VaryIndex {
        vary: vary.to_vec(),
        variants,
    });
    if let Err(e) = m.set(&index_key(base), index, ttl) {
        log::error!("proxy-cache: failed to update vary index for {base}: {e}");
    }
}

fn lookup_storage_key(m: &memory::Store, base: &str, req: &RequestInfo, ctx: &PluginCtx) -> String {
    match m.get(&index_key(base)) {
        Get::Found(i) => match &*i {
            Item::Index(i) if !i.vary.is_empty() => {
                variant_key(base, &signature(&i.vary, req, ctx))
            }
            _ => entry_key(base),
        },
        _ => entry_key(base),
    }
}

/// How long the upstream says an answer stays fresh (`parse_resource_ttl`).
fn resource_ttl(cc: &HashMap<String, Dir>, expires: Option<&str>) -> f64 {
    let max_age = num(cc, "s-maxage")
        .or_else(|| num(cc, "max-age"))
        .or_else(|| {
            let at = crate::plugins::hmac_auth::parse_http_time(expires?)?;
            Some(at as f64 - now())
        });
    max_age.map_or(0.0, |a| a.max(0.0))
}

/// How long nginx keeps an upstream answer: `None` when it does not.
fn nginx_validity(h: &[(String, String)], default: u64, at: f64) -> Option<f64> {
    if h.iter().any(|(k, _)| k == "set-cookie") {
        return None;
    }
    if h.iter().any(|(k, v)| k == "vary" && v.trim() == "*") {
        return None;
    }
    if let Some(x) = first(h, "x-accel-expires") {
        let x = x.trim();
        if let Some(ts) = x.strip_prefix('@') {
            let ts: f64 = ts.parse().ok()?;
            return (ts > at).then_some(ts - at);
        }
        if let Ok(n) = x.parse::<u64>() {
            return (n > 0).then_some(n as f64);
        }
    }
    if let Some(cc) = joined(h, "cache-control") {
        let cc = cc.to_ascii_lowercase();
        if ["no-cache", "no-store", "private"]
            .iter()
            .any(|d| cc.contains(d))
        {
            return None;
        }
        let found = cc
            .find("s-maxage=")
            .map(|i| i + 9)
            .or_else(|| cc.find("max-age=").map(|i| i + 8));
        if let Some(start) = found {
            let digits: String = cc[start..]
                .chars()
                .take_while(|c| c.is_ascii_digit())
                .collect();
            return match digits.parse::<u64>() {
                Ok(0) | Err(_) => None,
                Ok(n) => Some(n as f64),
            };
        }
    }
    if let Some(e) = first(h, "expires") {
        let at_expiry = crate::plugins::hmac_auth::parse_http_time(e)? as f64;
        return (at_expiry > at).then_some(at_expiry - at);
    }
    Some(default as f64)
}

/// Headers nginx keeps of the upstream's answer in a disk entry.
fn disk_headers(h: &[(String, String)]) -> Vec<(String, String)> {
    h.iter()
        .filter(|(k, _)| {
            !matches!(
                k.as_str(),
                "connection"
                    | "keep-alive"
                    | "transfer-encoding"
                    | "upgrade"
                    | "content-length"
                    | "date"
                    | "server"
                    | "x-pad"
                    | "trailer"
                    | "proxy-connection"
            ) && !k.starts_with("x-accel-")
        })
        .cloned()
        .collect()
}

pub struct ProxyCache {
    conf: Conf,
    zone: Zone,
    default_ttl: u64,
    key_has_identity: bool,
}

fn valid_item(s: &str) -> bool {
    match s.strip_prefix('$') {
        Some(v) => !v.is_empty() && v.chars().all(|c| c.is_ascii_alphanumeric() || c == '_'),
        None => s.chars().count() >= 2,
    }
}

impl ProxyCache {
    pub fn from_conf(v: &serde_json::Value) -> Result<Self, BuildError> {
        let conf: Conf = serde_json::from_value(v.clone()).map_err(|e| invalid(NAME, e))?;
        let bad = |why: String| Err(invalid(NAME, why));
        if conf.max_resp_body_size < 1 || conf.cache_ttl < 1 {
            return bad("max_resp_body_size and cache_ttl must be at least 1".into());
        }
        if conf.cache_zone.is_empty() || conf.cache_zone.len() > 100 {
            return bad("cache_zone must have 1 to 100 characters".into());
        }
        let disk = match conf.cache_strategy.as_str() {
            "disk" => true,
            "memory" => false,
            s => return bad(format!("cache_strategy {s:?} is not disk or memory")),
        };
        let lists = [
            Some(&conf.cache_key),
            conf.cache_bypass.as_ref(),
            conf.no_cache.as_ref(),
        ];
        for list in lists.into_iter().flatten() {
            if list.is_empty() {
                return bad("key lists need at least one item".into());
            }
            if let Some(i) = list.iter().find(|i| !valid_item(i)) {
                return bad(format!("{i:?} is neither text nor a $variable"));
            }
        }
        if let Some(k) = conf.cache_key.iter().find(|k| *k == "$request_method") {
            return bad(format!("cache_key variable {k} unsupported"));
        }
        let mut statuses = conf.cache_http_status.clone();
        statuses.sort();
        statuses.dedup();
        if statuses.len() != conf.cache_http_status.len()
            || statuses.is_empty()
            || statuses.iter().any(|s| !(200..=599).contains(s))
        {
            return bad("cache_http_status needs distinct statuses from 200 to 599".into());
        }
        let mut methods = conf.cache_method.clone();
        methods.sort();
        methods.dedup();
        if methods.len() != conf.cache_method.len()
            || methods.is_empty()
            || methods
                .iter()
                .any(|m| !matches!(m.as_str(), "GET" | "POST" | "HEAD"))
        {
            return bad("cache_method needs distinct methods among GET, POST and HEAD".into());
        }
        let z = zones();
        let zone = match z.get(&conf.cache_zone) {
            None => return bad(format!("cache_zone {} not found", conf.cache_zone)),
            Some(zone) => zone.clone(),
        };
        if matches!(zone, Zone::Disk(_)) != disk {
            return bad(format!(
                "invalid or empty cache_zone for cache_strategy: {}",
                conf.cache_strategy
            ));
        }
        let key_has_identity = conf.cache_key.iter().any(|k| {
            matches!(
                k.as_str(),
                "$consumer_name" | "$consumer_group_id" | "$remote_user" | "$http_authorization"
            )
        });
        Ok(ProxyCache {
            conf,
            zone,
            default_ttl: z.default_ttl,
            key_has_identity,
        })
    }

    fn method_matches(&self, method: &str) -> bool {
        self.conf.cache_method.iter().any(|m| m == method)
    }

    fn complex(items: &[String], lookup: &dyn Fn(&str) -> Option<String>) -> String {
        items
            .iter()
            .map(|i| match i.strip_prefix('$') {
                Some(v) => lookup(v).unwrap_or_default(),
                None => i.clone(),
            })
            .collect()
    }

    fn truthy(v: &str) -> bool {
        !v.is_empty() && v != "0"
    }

    fn request_value(items: &[String], req: &RequestInfo, ctx: &PluginCtx) -> String {
        Self::complex(items, &|v| vars::get(v, req, ctx).map(|c| c.into_owned()))
    }

    fn key(&self, req: &RequestInfo, ctx: &PluginCtx) -> String {
        let value = Self::request_value(&self.conf.cache_key, req, ctx);
        if !self.conf.consumer_isolation || self.key_has_identity {
            return value;
        }
        let identity = ctx
            .consumer_name()
            .filter(|n| !n.is_empty())
            .map(str::to_string)
            .or_else(|| vars::get("remote_user", req, ctx).map(|c| c.into_owned()))
            .filter(|n| !n.is_empty());
        match identity {
            Some(id) => format!("{id}\u{1}{value}"),
            None => value,
        }
    }

    fn limit(&self) -> usize {
        self.conf.max_resp_body_size.min(usize::MAX as u64) as usize
    }

    fn set_status(ctx: &mut PluginCtx, status: &str) {
        ctx.response_headers
            .retain(|(k, _)| !k.eq_ignore_ascii_case(STATUS_HEADER));
        ctx.response_headers
            .push((STATUS_HEADER.into(), status.into()));
    }

    /// The access phase with the cache key already computed (graphql-proxy-cache
    /// computes its own).
    pub(super) async fn access_keyed(
        &self,
        key: String,
        req: &RequestInfo<'_>,
        ctx: &mut PluginCtx,
    ) -> Outcome {
        match &self.zone {
            Zone::Memory(m) => self.access_memory(m, key, req, ctx),
            Zone::Disk(d) => self.access_disk(d, key, req, ctx).await,
        }
    }

    /// The handler configuration graphql-proxy-cache hands APISIX's memory
    /// and disk handlers: GET and POST, status 200, no body limit.
    pub(super) fn for_graphql(zone: Zone, cache_ttl: i64, cache_set_cookie: bool) -> Self {
        let disk = matches!(zone, Zone::Disk(_));
        ProxyCache {
            conf: Conf {
                max_resp_body_size: u64::MAX,
                cache_strategy: if disk { "disk" } else { "memory" }.into(),
                cache_method: vec!["GET".into(), "POST".into()],
                cache_http_status: vec![200],
                cache_ttl,
                cache_set_cookie,
                ..Conf::default()
            },
            zone,
            default_ttl: zones().default_ttl,
            key_has_identity: true,
        }
    }

    fn access_memory(
        &self,
        m: &memory::Store,
        key: String,
        req: &RequestInfo,
        ctx: &mut PluginCtx,
    ) -> Outcome {
        let cc = directives(vars::get("http_cache_control", req, ctx).as_deref());
        let purge = req.method == "PURGE";
        if !purge {
            let bypass = self
                .conf
                .cache_bypass
                .as_ref()
                .is_some_and(|b| Self::truthy(&Self::request_value(b, req, ctx)))
                || (self.conf.cache_control
                    && (cc.contains_key("no-store") || cc.contains_key("no-cache")));
            let refused = if !self.method_matches(req.method) {
                Some("MISS")
            } else if bypass {
                Some("BYPASS")
            } else {
                None
            };
            if let Some(status) = refused {
                Self::set_status(ctx, status);
                return Outcome::Continue;
            }
        }
        if purge {
            let known =
                m.get_stale(&entry_key(&key)).is_some() || m.get_stale(&index_key(&key)).is_some();
            if !known {
                return Outcome::Reply(Reply::status_page(404));
            }
            purge_all_variants(m, &key);
            return Outcome::Reply(empty(200));
        }
        let mut state = State::new(false, key, self.limit());
        state.store = true;
        let storage = lookup_storage_key(m, &state.key, req, ctx);
        let found = m.get(&storage);
        ctx.proxy_cache = Some(Box::new(state));
        let entry = match found {
            Get::Expired(_) => {
                Self::set_status(ctx, "EXPIRED");
                return Outcome::Continue;
            }
            Get::Found(item) => match &*item {
                Item::Entry(e) => e.clone(),
                Item::Index(_) => {
                    Self::set_status(ctx, "MISS");
                    return Outcome::Continue;
                }
            },
            Get::NotFound => {
                Self::set_status(ctx, "MISS");
                if self.conf.cache_control && cc.contains_key("only-if-cached") {
                    return Outcome::Reply(Reply::status_page(504));
                }
                return Outcome::Continue;
            }
        };
        let age = now() - entry.timestamp;
        let stale = if self.conf.cache_control {
            num(&cc, "max-age").is_some_and(|a| age > a)
                || num(&cc, "max-stale").is_some_and(|s| age - entry.ttl > s)
                || num(&cc, "min-fresh").is_some_and(|f| entry.ttl - age < f)
        } else {
            age > entry.ttl
        };
        if stale {
            Self::set_status(ctx, "STALE");
            return Outcome::Continue;
        }
        if let Some(s) = ctx.proxy_cache.as_mut() {
            s.hit = true;
        }
        let mut seen: Vec<&str> = Vec::new();
        for (k, v) in &entry.headers {
            let cache_header = k == "expires" || k == "cache-control";
            if self.conf.hide_cache_headers && cache_header {
                ctx.response_headers
                    .retain(|(h, _)| !h.eq_ignore_ascii_case(k));
                continue;
            }
            if HOP_BY_HOP.contains(&k.as_str()) || k.contains("ratelimit-remaining") {
                continue;
            }
            if seen.contains(&k.as_str()) {
                ctx.response_add_headers.push((k.clone(), v.clone()));
            } else {
                seen.push(k);
                ctx.response_headers
                    .retain(|(h, _)| !h.eq_ignore_ascii_case(k));
                ctx.response_headers.push((k.clone(), v.clone()));
            }
        }
        ctx.response_headers
            .push(("Age".into(), (age.floor() as i64).to_string()));
        Self::set_status(ctx, "HIT");
        ctx.reply_body = Some(entry.body.clone());
        Outcome::Reply(Reply {
            status: entry.status,
            headers: Vec::new(),
            body: String::new(),
        })
    }

    async fn access_disk(
        &self,
        d: &Arc<disk::Store>,
        key: String,
        req: &RequestInfo<'_>,
        ctx: &mut PluginCtx,
    ) -> Outcome {
        if req.method == "PURGE" {
            return if d.remove(&key).await {
                Outcome::Reply(empty(200))
            } else {
                Outcome::Reply(Reply::status_page(404))
            };
        }
        let bypass = !self.method_matches(req.method)
            || self
                .conf
                .cache_bypass
                .as_ref()
                .is_some_and(|b| Self::truthy(&Self::request_value(b, req, ctx)));
        let mut state = State::new(true, key, self.limit());
        state.zone = Some(d.clone());
        // proxy_cache_methods GET HEAD POST: other methods skip the cache
        if !matches!(req.method, "GET" | "HEAD" | "POST") {
            ctx.proxy_cache = Some(Box::new(state));
            return Outcome::Continue;
        }
        state.store = true;
        if req.method == "HEAD" {
            // proxy_cache_convert_head: the answer can serve GET too
            ctx.upstream_method = Some("GET".into());
        }
        if bypass {
            state.status = Some("BYPASS");
            ctx.proxy_cache = Some(Box::new(state));
            return Outcome::Continue;
        }
        // the answer just sent may still be on its way to the file (nginx
        // has it in place when the answer ends)
        d.settle(&state.key, SETTLE).await;
        let found = match d.read(&state.key).await {
            Some(main) if !main.vary.is_empty() => {
                let sig = signature(&main.vary, req, ctx);
                if sig == main.variant {
                    Some(main)
                } else {
                    d.read(&disk_variant_key(&state.key, &sig))
                        .await
                        .filter(|v| v.variant == sig)
                }
            }
            other => other,
        };
        let Some(c) = found else {
            state.status = Some("MISS");
            ctx.proxy_cache = Some(Box::new(state));
            return Outcome::Continue;
        };
        if !disk_fresh(c.entry.timestamp, c.entry.ttl, now()) {
            state.status = Some("EXPIRED");
            ctx.proxy_cache = Some(Box::new(state));
            return Outcome::Continue;
        }
        state.status = Some("HIT");
        state.hit = true;
        state.upstream = Some(c.entry.headers.clone());
        ctx.proxy_cache = Some(Box::new(state));
        ctx.reply_body = Some(c.entry.body.clone());
        Outcome::Reply(Reply {
            status: c.entry.status,
            headers: c.entry.headers,
            body: String::new(),
        })
    }

    fn header_filter_memory(
        &self,
        req: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) {
        let Some(state) = ctx.proxy_cache.as_ref() else {
            return;
        };
        if state.hit || !state.store {
            return;
        }
        let res_headers: Vec<(String, String)> = header_list(resp)
            .into_iter()
            .filter(|(k, _)| k != "date")
            .collect();
        let upstream = |h: &str| vars::get_response(&format!("upstream_http_{h}"), req, ctx, resp);
        let cc = directives(upstream("cache_control").as_deref());
        let expires = upstream("expires");
        let vary = upstream("vary");
        let cacheable = self.cacheable_response(req, ctx, resp, &cc, vary.as_deref());
        let ttl = if self.conf.cache_control {
            resource_ttl(&cc, expires.as_deref())
        } else {
            self.conf.cache_ttl as f64
        };
        if self.conf.hide_cache_headers {
            resp.remove_header("cache-control");
            resp.remove_header("expires");
        }
        let status = resp.status.as_u16();
        let Some(state) = ctx.proxy_cache.as_mut() else {
            return;
        };
        if cacheable {
            state.headers = res_headers;
            state.ttl = ttl;
            state.status_code = status;
            state.vary = vary_list(vary.as_deref()).unwrap_or_default();
        } else {
            ctx.proxy_cache = None;
        }
    }

    fn cacheable_response(
        &self,
        req: &RequestInfo,
        ctx: &PluginCtx,
        resp: &ResponseHeader,
        cc: &HashMap<String, Dir>,
        vary: Option<&str>,
    ) -> bool {
        let status = resp.status.as_u16() as i64;
        if !self.conf.cache_http_status.contains(&status) {
            return false;
        }
        if let Some(n) = &self.conf.no_cache {
            let v = Self::complex(n, &|v| vars::get_response(v, req, ctx, resp));
            if Self::truthy(&v) {
                return false;
            }
        }
        if ["private", "no-store", "no-cache"]
            .iter()
            .any(|d| cc.contains_key(*d))
        {
            return false;
        }
        if self.conf.cache_control
            && resource_ttl(
                cc,
                vars::get_response("upstream_http_expires", req, ctx, resp).as_deref(),
            ) <= 0.0
        {
            return false;
        }
        if !self.conf.cache_set_cookie
            && resp
                .headers
                .get_all("set-cookie")
                .iter()
                .any(|v| !v.is_empty())
        {
            return false;
        }
        if vary.is_some() && vary_list(vary).is_none() {
            return false;
        }
        true
    }

    fn header_filter_disk(
        &self,
        req: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) {
        let Some(state) = ctx.proxy_cache.as_ref() else {
            return;
        };
        let mut no_cache = !(self.method_matches(req.method)
            && self
                .conf
                .cache_http_status
                .contains(&(resp.status.as_u16() as i64)));
        if let Some(n) = &self.conf.no_cache {
            let v = Self::complex(n, &|v| vars::get_response(v, req, ctx, resp));
            no_cache |= Self::truthy(&v);
        }
        let upstream = if state.hit {
            state.upstream.clone()
        } else {
            ctx.upstream_status.and(state.upstream.clone())
        };
        let status = state.status;
        resp.remove_header("cache-control");
        resp.remove_header("expires");
        if !self.conf.hide_cache_headers {
            if let Some(h) = &upstream {
                for name in ["cache-control", "expires"] {
                    for (_, v) in h.iter().filter(|(k, _)| k == name) {
                        let _ = resp.append_header(name, v.as_str());
                    }
                }
            }
        }
        resp.remove_header(STATUS_HEADER);
        if let Some(s) = status {
            let _ = resp.insert_header(STATUS_HEADER, s);
        }
        if let Some(state) = ctx.proxy_cache.as_mut() {
            if no_cache || ctx.upstream_status.is_none() {
                state.store = false;
                state.buf = Vec::new();
            }
        }
    }

    fn write_memory(&self, m: &memory::Store, req: &RequestInfo, ctx: &PluginCtx, state: State) {
        let base = &state.key;
        let entry = Entry {
            status: state.status_code,
            headers: state.headers,
            body: Bytes::from(state.buf),
            ttl: state.ttl,
            timestamp: now(),
        };
        let storage = if !state.vary.is_empty() {
            let sig = signature(&state.vary, req, ctx);
            update_vary_index(m, base, &state.vary, &sig, state.ttl);
            m.purge(&entry_key(base));
            variant_key(base, &sig)
        } else {
            if matches!(m.get(&index_key(base)), Get::Found(_)) {
                purge_all_variants(m, base);
            }
            entry_key(base)
        };
        if let Err(e) = m.set(&storage, Item::Entry(entry), state.ttl) {
            log::error!("proxy-cache: failed to set cache: {e}");
        }
    }

    fn write_disk(&self, d: Arc<disk::Store>, req: &RequestInfo, ctx: &PluginCtx, state: State) {
        let announced = state.announced;
        let give_up = || {
            if announced {
                d.abandon_write(&state.key);
            }
        };
        let Some(upstream) = state.upstream.as_ref() else {
            return give_up();
        };
        let at = now();
        let Some(ttl) = nginx_validity(upstream, self.default_ttl, at.floor()) else {
            return give_up();
        };
        let Some(vary) = vary_list(joined(upstream, "vary").as_deref()) else {
            return give_up();
        };
        let variant = signature(&vary, req, ctx);
        let mut c = Cached {
            key: state.key,
            entry: Entry {
                status: state.status_code,
                headers: disk_headers(upstream),
                body: Bytes::from(state.buf),
                ttl,
                timestamp: at,
            },
            vary,
            variant,
        };
        let key = c.key.clone();
        let Ok(rt) = tokio::runtime::Handle::try_current() else {
            log::warn!("proxy-cache: no runtime to write {}", c.key);
            if announced {
                d.abandon_write(&key);
            }
            return;
        };
        // a body ended by trailers (no `upstream_ended`) is announced here
        if !announced {
            d.begin_write(&key);
        }
        rt.spawn(async move {
            if !c.vary.is_empty() {
                // the key's file holds one variant, the others their own
                if let Some(main) = d.read(&c.key).await {
                    if main.vary == c.vary && main.variant != c.variant {
                        c.key = disk_variant_key(&c.key, &c.variant);
                    }
                }
            }
            if let Err(e) = d.write_pending(&key, &c).await {
                log::error!("proxy-cache: failed to write {}: {e}", c.key);
            }
        });
    }
}

/// How long a disk lookup waits for an answer still being written.
const SETTLE: std::time::Duration = std::time::Duration::from_secs(1);

/// An answer with a status and nothing else (`ngx.exit(status)`), typed
/// as nginx's `default_type`.
pub(super) fn empty(status: u16) -> Reply {
    Reply {
        status,
        headers: vec![("content-type".into(), "text/plain".into())],
        body: String::new(),
    }
}

impl Plugin for ProxyCache {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        1085
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        match &self.zone {
            Zone::Memory(m) => self.access_memory(m, self.key(req, ctx), req, ctx),
            Zone::Disk(_) => Outcome::Continue,
        }
    }
    fn is_io(&self) -> bool {
        true
    }
    fn access_io<'a>(
        &'a self,
        req: &'a RequestInfo<'a>,
        ctx: &'a mut PluginCtx,
        _: &'a Consumers,
    ) -> IoFuture<'a> {
        Box::pin(async move { self.access_keyed(self.key(req, ctx), req, ctx).await })
    }
    fn on_response(&self) -> bool {
        true
    }
    fn header_filter(
        &self,
        req: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) -> Option<usize> {
        match &self.zone {
            Zone::Memory(_) => self.header_filter_memory(req, resp, ctx),
            Zone::Disk(_) => self.header_filter_disk(req, resp, ctx),
        }
        None
    }
    fn log(&self, req: &RequestInfo, ctx: &mut PluginCtx) {
        let Some(state) = ctx.proxy_cache.take() else {
            return;
        };
        if !state.store || state.hit || state.oversized || ctx.response_failed {
            if let (true, Some(d)) = (state.announced, &state.zone) {
                d.abandon_write(&state.key);
            }
            return;
        }
        match &self.zone {
            Zone::Memory(m) => self.write_memory(m, req, ctx, *state),
            Zone::Disk(d) => self.write_disk(d.clone(), req, ctx, *state),
        }
    }
}

/// Whether a disk entry stored at `timestamp` for `ttl` seconds is fresh
/// at `at`: nginx counts whole seconds, stale once `valid_sec < now`.
fn disk_fresh(timestamp: f64, ttl: f64, at: f64) -> bool {
    at.floor() <= timestamp.floor() + ttl
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, Req};
    use serde_json::json;

    fn plugin(conf: serde_json::Value) -> ProxyCache {
        ProxyCache::from_conf(&conf).unwrap()
    }

    fn memory_plugin(extra: serde_json::Value) -> ProxyCache {
        let mut conf = json!({"cache_strategy": "memory", "cache_zone": "memory_cache"});
        for (k, v) in extra.as_object().unwrap() {
            conf[k] = v.clone();
        }
        // each test its own zone, so tests do not share entries
        let mut p = plugin(conf);
        p.zone = Zone::Memory(Arc::new(memory::Store::new(1 << 20)));
        p
    }

    fn disk_plugin(extra: serde_json::Value) -> ProxyCache {
        let mut conf = json!({});
        for (k, v) in extra.as_object().unwrap() {
            conf[k] = v.clone();
        }
        let mut p = plugin(conf);
        let root = std::env::temp_dir().join(format!(
            "fogw-pc-{}-{}",
            std::process::id(),
            rand::random::<u32>()
        ));
        p.zone = Zone::Disk(Arc::new(disk::Store::new(
            root,
            vec![1, 2],
            1 << 20,
            1 << 20,
        )));
        p
    }

    fn run(p: &ProxyCache, req: &Req, ctx: &mut PluginCtx) -> Outcome {
        block_on(async { p.access_io(&req.info(), ctx, &Consumers::default()).await })
    }

    fn status_of(ctx: &PluginCtx) -> Option<&str> {
        ctx.response_headers
            .iter()
            .find(|(k, _)| k == STATUS_HEADER)
            .map(|(_, v)| v.as_str())
    }

    fn upstream_resp(status: u16, headers: &[(&str, &str)]) -> ResponseHeader {
        let mut r = ResponseHeader::build(status, None).unwrap();
        for (k, v) in headers {
            r.append_header(k.to_string(), *v).unwrap();
        }
        r
    }

    /// One request through the plugin: access, then (on a miss) the
    /// upstream answer through the response phases. Returns the status
    /// header and the answer's body.
    fn exchange(
        p: &ProxyCache,
        req: &Req,
        answer: (u16, &[(&str, &str)], &str),
    ) -> (Option<String>, u16, Vec<u8>, PluginCtx) {
        block_on(async {
            let mut ctx = PluginCtx::default();
            let out = p
                .access_io(&req.info(), &mut ctx, &Consumers::default())
                .await;
            let r = respond(p, req, answer, out, ctx);
            // disk writes are spawned: let them finish before the runtime
            // goes (a fixed wait lost writes on a loaded machine)
            if let Zone::Disk(d) = &p.zone {
                let deadline = std::time::Instant::now() + std::time::Duration::from_secs(10);
                while d.writing() && std::time::Instant::now() < deadline {
                    tokio::time::sleep(std::time::Duration::from_millis(1)).await;
                }
            }
            r
        })
    }

    fn respond(
        p: &ProxyCache,
        req: &Req,
        answer: (u16, &[(&str, &str)], &str),
        out: Outcome,
        mut ctx: PluginCtx,
    ) -> (Option<String>, u16, Vec<u8>, PluginCtx) {
        let info = req.info();
        match out {
            Outcome::Reply(r) => {
                let mut h = upstream_resp(r.status, &[]);
                for (k, v) in &r.headers {
                    h.append_header(k.clone(), v.as_str()).unwrap();
                }
                for (k, v) in &ctx.response_headers {
                    h.insert_header(k.clone(), v.as_str()).unwrap();
                }
                p.header_filter(&info, &mut h, &mut ctx);
                let body = ctx
                    .reply_body
                    .take()
                    .map(|b| b.to_vec())
                    .unwrap_or_else(|| r.body.into_bytes());
                let status = h
                    .headers
                    .get(STATUS_HEADER)
                    .and_then(|v| v.to_str().ok())
                    .map(str::to_string)
                    .or_else(|| status_of(&ctx).map(str::to_string));
                p.log(&info, &mut ctx);
                (status, r.status, body, ctx)
            }
            Outcome::Continue => {
                let (code, headers, body) = answer;
                let mut h = upstream_resp(code, headers);
                ctx.upstream_status = Some(code);
                upstream_response(&mut ctx, &h);
                for (k, v) in &ctx.response_headers {
                    h.insert_header(k.clone(), v.as_str()).unwrap();
                }
                capture_upstream(&mut ctx, body.as_bytes());
                p.header_filter(&info, &mut h, &mut ctx);
                upstream_ended(&mut ctx);
                capture(&mut ctx, body.as_bytes());
                let status = h
                    .headers
                    .get(STATUS_HEADER)
                    .and_then(|v| v.to_str().ok())
                    .map(str::to_string);
                p.log(&info, &mut ctx);
                (status, code, body.as_bytes().to_vec(), ctx)
            }
        }
    }

    fn get(path: &str) -> Req {
        let mut r = Req::get(path);
        r.host = "example.com".into();
        r
    }

    #[test]
    fn the_configuration_is_checked_as_apisix_checks_it() {
        assert!(ProxyCache::from_conf(&json!({})).is_ok());
        let err = |c: serde_json::Value| format!("{:?}", ProxyCache::from_conf(&c).err().unwrap());
        assert!(err(json!({"cache_zone": "nope"})).contains("cache_zone nope not found"));
        assert!(err(json!({"cache_strategy": "memory"}))
            .contains("invalid or empty cache_zone for cache_strategy: memory"));
        assert!(err(json!({"cache_zone": "memory_cache"}))
            .contains("invalid or empty cache_zone for cache_strategy: disk"));
        assert!(err(json!({"cache_key": ["$request_method"]}))
            .contains("cache_key variable $request_method unsupported"));
        assert!(err(json!({"cache_key": ["$a-b"]})).contains("neither"));
        assert!(err(json!({"cache_method": ["PUT"]})).contains("cache_method"));
        assert!(err(json!({"cache_http_status": [200, 200]})).contains("cache_http_status"));
        assert!(err(json!({"cache_ttl": 0})).contains("at least 1"));
    }

    #[test]
    fn memory_misses_then_hits_with_age_and_the_stored_headers() {
        let p = memory_plugin(json!({}));
        let req = get("/a");
        let ok = (
            200,
            &[("content-type", "text/plain"), ("x-up", "1")][..],
            "hello",
        );
        let (s, _, _, _) = exchange(&p, &req, ok);
        assert_eq!(s.as_deref(), Some("MISS"));
        let (s, code, body, ctx) = exchange(&p, &req, (500, &[], "unused"));
        assert_eq!(
            (s.as_deref(), code, body.as_slice()),
            (Some("HIT"), 200, &b"hello"[..])
        );
        let h: HashMap<_, _> = ctx.response_headers.iter().cloned().collect();
        assert_eq!(h.get("x-up").map(String::as_str), Some("1"));
        assert_eq!(
            h.get("content-type").map(String::as_str),
            Some("text/plain")
        );
        assert_eq!(h.get("Age").map(String::as_str), Some("0"));
        // another host is another key
        let mut other = get("/a");
        other.host = "other.com".into();
        assert_eq!(exchange(&p, &other, ok).0.as_deref(), Some("MISS"));
    }

    #[test]
    fn memory_keeps_only_listed_statuses_and_methods() {
        let p = memory_plugin(json!({}));
        let req = get("/s");
        assert_eq!(
            exchange(&p, &req, (500, &[], "e")).0.as_deref(),
            Some("MISS")
        );
        assert_eq!(
            exchange(&p, &req, (200, &[], "ok")).0.as_deref(),
            Some("MISS")
        );
        assert_eq!(
            exchange(&p, &req, (200, &[], "ok")).0.as_deref(),
            Some("HIT")
        );
        let mut post = get("/s");
        post.method = "POST".into();
        let mut ctx = PluginCtx::default();
        run(&p, &post, &mut ctx);
        assert_eq!(status_of(&ctx), Some("MISS"));
        assert!(ctx.proxy_cache.is_none(), "not stored");
    }

    #[test]
    fn memory_refuses_what_the_upstream_marks_private_or_sets_cookies() {
        let p = memory_plugin(json!({}));
        for (path, h) in [
            ("/p", ("cache-control", "private")),
            ("/n", ("cache-control", "no-store")),
            ("/c", ("set-cookie", "a=1")),
            ("/v", ("vary", "*")),
        ] {
            let req = get(path);
            exchange(&p, &req, (200, &[h], "x"));
            assert_eq!(
                exchange(&p, &req, (200, &[], "x")).0.as_deref(),
                Some("MISS"),
                "{path}"
            );
        }
        let cookies = memory_plugin(json!({"cache_set_cookie": true}));
        let req = get("/c");
        exchange(&cookies, &req, (200, &[("set-cookie", "a=1")], "x"));
        assert_eq!(
            exchange(&cookies, &req, (200, &[], "x")).0.as_deref(),
            Some("HIT")
        );
    }

    #[test]
    fn memory_answers_vary_by_the_request_headers() {
        let p = memory_plugin(json!({}));
        let mut fr = get("/v");
        fr.headers.insert("accept-language", "fr".parse().unwrap());
        let mut en = get("/v");
        en.headers.insert("accept-language", "en".parse().unwrap());
        let vary = &[("vary", "Accept-Language")][..];
        assert_eq!(
            exchange(&p, &fr, (200, vary, "bonjour")).0.as_deref(),
            Some("MISS")
        );
        assert_eq!(
            exchange(&p, &en, (200, vary, "hello")).0.as_deref(),
            Some("MISS")
        );
        let (s, _, body, _) = exchange(&p, &fr, (200, vary, "x"));
        assert_eq!(
            (s.as_deref(), body.as_slice()),
            (Some("HIT"), &b"bonjour"[..])
        );
        let (s, _, body, _) = exchange(&p, &en, (200, vary, "x"));
        assert_eq!(
            (s.as_deref(), body.as_slice()),
            (Some("HIT"), &b"hello"[..])
        );
        // PURGE clears every variant
        let mut purge = get("/v");
        purge.method = "PURGE".into();
        let (_, code, _, _) = exchange(&p, &purge, (200, &[], ""));
        assert_eq!(code, 200);
        assert_eq!(
            exchange(&p, &fr, (200, vary, "x")).0.as_deref(),
            Some("MISS")
        );
        let (_, code, _, _) = exchange(&p, &get_purge("/none"), (200, &[], ""));
        assert_eq!(code, 404);
    }

    fn get_purge(path: &str) -> Req {
        let mut r = get(path);
        r.method = "PURGE".into();
        r
    }

    #[test]
    fn memory_honors_the_client_cache_control_when_asked() {
        let p = memory_plugin(json!({"cache_control": true}));
        let req = get("/cc");
        let fresh = &[("cache-control", "max-age=60")][..];
        assert_eq!(
            exchange(&p, &req, (200, fresh, "x")).0.as_deref(),
            Some("MISS")
        );
        assert_eq!(
            exchange(&p, &req, (200, fresh, "x")).0.as_deref(),
            Some("HIT")
        );
        let mut no_cache = get("/cc");
        no_cache
            .headers
            .insert("cache-control", "no-cache".parse().unwrap());
        assert_eq!(
            exchange(&p, &no_cache, (200, fresh, "x")).0.as_deref(),
            Some("BYPASS")
        );
        let mut min_fresh = get("/cc");
        min_fresh
            .headers
            .insert("cache-control", "min-fresh=120".parse().unwrap());
        assert_eq!(
            exchange(&p, &min_fresh, (200, fresh, "x")).0.as_deref(),
            Some("STALE")
        );
        let mut only = get("/none");
        only.headers
            .insert("cache-control", "only-if-cached".parse().unwrap());
        let (s, code, _, _) = exchange(&p, &only, (200, fresh, "x"));
        assert_eq!((s.as_deref(), code), (Some("MISS"), 504));
        // without max-age the answer is not kept
        let bare = get("/bare");
        exchange(&p, &bare, (200, &[], "x"));
        assert_eq!(
            exchange(&p, &bare, (200, &[], "x")).0.as_deref(),
            Some("MISS")
        );
    }

    #[test]
    fn memory_does_not_keep_bodies_at_the_limit() {
        let p = memory_plugin(json!({"max_resp_body_size": 5}));
        let req = get("/big");
        exchange(&p, &req, (200, &[], "12345"));
        assert_eq!(
            exchange(&p, &req, (200, &[], "1234")).0.as_deref(),
            Some("MISS")
        );
        assert_eq!(
            exchange(&p, &req, (200, &[], "x")).0.as_deref(),
            Some("HIT")
        );
    }

    #[test]
    fn consumers_get_their_own_entries() {
        let p = memory_plugin(json!({}));
        let req = get("/me");
        let mut alice = PluginCtx {
            consumer: Some(Arc::new(crate::plugins::Consumer::new("alice"))),
            ..Default::default()
        };
        let anon = PluginCtx::default();
        assert_eq!(p.key(&req.info(), &alice), "alice\u{1}example.com/me");
        assert_eq!(p.key(&req.info(), &anon), "example.com/me");
        let shared = memory_plugin(json!({"consumer_isolation": false}));
        assert_eq!(shared.key(&req.info(), &alice), "example.com/me");
        // a key that names the consumer is not prefixed again
        let own = memory_plugin(json!({"cache_key": ["$consumer_name", "::", "$uri"]}));
        assert_eq!(own.key(&req.info(), &alice), "alice::/me");
        // a single character is not a valid literal, as in APISIX's schema
        assert!(ProxyCache::from_conf(&json!({"cache_key": [":"]})).is_err());
        alice.consumer = None;
        assert_eq!(own.key(&req.info(), &alice), "::/me");
    }

    #[test]
    fn disk_follows_nginx_validity_rules() {
        let at = 1000.0;
        let v = |h: &[(&str, &str)]| {
            let h: Vec<(String, String)> = h
                .iter()
                .map(|(k, v)| (k.to_string(), v.to_string()))
                .collect();
            nginx_validity(&h, 10, at)
        };
        assert_eq!(v(&[]), Some(10.0));
        assert_eq!(v(&[("cache-control", "public, max-age=60")]), Some(60.0));
        assert_eq!(v(&[("cache-control", "max-age=60, s-maxage=5")]), Some(5.0));
        assert_eq!(v(&[("cache-control", "max-age=0")]), None);
        assert_eq!(v(&[("cache-control", "private, max-age=60")]), None);
        assert_eq!(
            v(&[("x-accel-expires", "30"), ("cache-control", "no-cache")]),
            Some(30.0)
        );
        assert_eq!(v(&[("x-accel-expires", "0")]), None);
        assert_eq!(v(&[("set-cookie", "a=1")]), None);
        assert_eq!(v(&[("vary", "*")]), None);
        assert_eq!(v(&[("expires", "Thu, 01 Jan 1970 00:00:00 GMT")]), None);
        assert_eq!(
            v(&[("expires", "Thu, 01 Jan 1970 00:20:00 GMT")]),
            Some(200.0)
        );
    }

    #[test]
    fn disk_freshness_counts_whole_seconds_as_nginx() {
        // stored late in second 1000: valid_sec = 1000 + ttl
        assert!(disk_fresh(1000.9, 1.0, 1001.999));
        assert!(!disk_fresh(1000.9, 1.0, 1002.0));
        assert!(disk_fresh(1000.9, 0.0, 1000.999));
        assert!(!disk_fresh(1000.9, 0.0, 1001.0));
    }

    /// Through the plugin, with margins no turn of the second can cross:
    /// fresh for this second and the next, stale since a second ago.
    #[test]
    fn disk_entries_are_served_while_fresh() {
        let p = disk_plugin(json!({}));
        let Zone::Disk(d) = &p.zone else {
            unreachable!()
        };
        let c = |key: &str, ttl: f64, timestamp: f64| Cached {
            key: key.into(),
            entry: Entry {
                status: 200,
                headers: vec![],
                body: Bytes::from_static(b"x"),
                ttl,
                timestamp,
            },
            vary: vec![],
            variant: String::new(),
        };
        block_on(async {
            d.write(&c("example.com/one", 1.0, now())).await.unwrap();
            d.write(&c("example.com/zero", 0.0, now() - 1.0))
                .await
                .unwrap();
        });
        assert_eq!(
            exchange(&p, &get("/one"), (200, &[], "y")).0.as_deref(),
            Some("HIT")
        );
        assert_eq!(
            exchange(&p, &get("/zero"), (200, &[], "y")).0.as_deref(),
            Some("EXPIRED")
        );
    }

    #[test]
    fn disk_misses_then_hits_and_purge_removes_the_file() {
        let p = disk_plugin(json!({}));
        let req = get("/d");
        let ok = &[
            ("content-type", "text/plain"),
            ("cache-control", "max-age=60"),
        ][..];
        assert_eq!(
            exchange(&p, &req, (200, ok, "disk!")).0.as_deref(),
            Some("MISS")
        );
        let (s, code, body, _) = exchange(&p, &req, (500, &[], "x"));
        assert_eq!(
            (s.as_deref(), code, body.as_slice()),
            (Some("HIT"), 200, &b"disk!"[..])
        );
        let (_, code, _, _) = exchange(&p, &get_purge("/d"), (200, &[], ""));
        assert_eq!(code, 200);
        let (_, code, _, _) = exchange(&p, &get_purge("/d"), (200, &[], ""));
        assert_eq!(code, 404);
        assert_eq!(
            exchange(&p, &req, (200, ok, "x")).0.as_deref(),
            Some("MISS")
        );
    }

    /// The request right after a stored answer finds it, as on nginx,
    /// though the file is written once the answer has gone.
    #[test]
    fn disk_the_next_request_finds_the_answer_just_sent() {
        let p = disk_plugin(json!({}));
        let ok = &[
            ("content-type", "text/plain"),
            ("cache-control", "max-age=60"),
        ][..];
        block_on(async {
            for n in 0..20 {
                let req = get(&format!("/now/{n}"));
                let mut ctx = PluginCtx::default();
                let out = p
                    .access_io(&req.info(), &mut ctx, &Consumers::default())
                    .await;
                let (s, ..) = respond(&p, &req, (200, ok, "first"), out, ctx);
                assert_eq!(s.as_deref(), Some("MISS"));
                let mut ctx = PluginCtx::default();
                let out = p
                    .access_io(&req.info(), &mut ctx, &Consumers::default())
                    .await;
                let (s, _, body, _) = respond(&p, &req, (200, ok, "second"), out, ctx);
                assert_eq!(
                    (s.as_deref(), body.as_slice()),
                    (Some("HIT"), &b"first"[..]),
                    "#{n}"
                );
            }
        });
    }

    /// The write is announced when the upstream's body ends, before the
    /// client has the end of it; an answer then not stored lets it go.
    #[test]
    fn disk_the_write_is_announced_when_the_body_ends() {
        let p = disk_plugin(json!({}));
        let Zone::Disk(d) = &p.zone else {
            unreachable!()
        };
        let ok = &[
            ("content-type", "text/plain"),
            ("cache-control", "max-age=60"),
        ][..];
        block_on(async {
            for failed in [false, true] {
                let req = get(&format!("/ended/{failed}"));
                let info = req.info();
                let mut ctx = PluginCtx::default();
                p.access_io(&info, &mut ctx, &Consumers::default()).await;
                let key = ctx.proxy_cache.as_ref().unwrap().key.clone();
                let mut h = upstream_resp(200, ok);
                ctx.upstream_status = Some(200);
                upstream_response(&mut ctx, &h);
                p.header_filter(&info, &mut h, &mut ctx);
                capture_upstream(&mut ctx, b"body");
                assert!(!d.is_pending(&key), "announced before the end");
                upstream_ended(&mut ctx);
                assert!(d.is_pending(&key));
                ctx.response_failed = failed;
                p.log(&info, &mut ctx);
                d.settle(&key, std::time::Duration::from_secs(1)).await;
                assert!(!d.is_pending(&key));
                assert_eq!(d.read(&key).await.is_some(), !failed, "failed: {failed}");
            }
        });
    }

    /// An answer that is not stored after all (it failed on the way) holds
    /// no request back.
    #[test]
    fn disk_an_answer_not_stored_holds_nothing_back() {
        let p = disk_plugin(json!({}));
        let req = get("/failed");
        let ok = &[
            ("content-type", "text/plain"),
            ("cache-control", "max-age=60"),
        ][..];
        block_on(async {
            let info = req.info();
            let mut ctx = PluginCtx::default();
            let out = p.access_io(&info, &mut ctx, &Consumers::default()).await;
            assert!(matches!(out, Outcome::Continue));
            let mut h = upstream_resp(200, ok);
            ctx.upstream_status = Some(200);
            upstream_response(&mut ctx, &h);
            capture_upstream(&mut ctx, b"cut");
            p.header_filter(&info, &mut h, &mut ctx);
            capture(&mut ctx, b"cut");
            ctx.response_failed = true;
            p.log(&info, &mut ctx);

            let started = std::time::Instant::now();
            let mut ctx = PluginCtx::default();
            let out = p.access_io(&info, &mut ctx, &Consumers::default()).await;
            let (s, ..) = respond(&p, &req, (200, ok, "whole"), out, ctx);
            assert_eq!(s.as_deref(), Some("MISS"));
            assert!(
                started.elapsed() < std::time::Duration::from_millis(300),
                "{:?}",
                started.elapsed()
            );
        });
    }

    #[test]
    fn disk_bypasses_other_methods_and_fetches_head_as_get() {
        let p = disk_plugin(json!({}));
        let mut post = get("/m");
        post.method = "POST".into();
        assert_eq!(
            exchange(&p, &post, (200, &[], "x")).0.as_deref(),
            Some("BYPASS")
        );
        let mut put = get("/m");
        put.method = "PUT".into();
        assert_eq!(exchange(&p, &put, (200, &[], "x")).0, None);
        let mut head = get("/h");
        head.method = "HEAD".into();
        let (s, _, _, ctx) = exchange(&p, &head, (200, &[], "body of get"));
        assert_eq!(s.as_deref(), Some("MISS"));
        assert_eq!(ctx.upstream_method.as_deref(), Some("GET"));
        let (s, _, body, _) = exchange(&p, &get("/h"), (500, &[], "x"));
        assert_eq!(
            (s.as_deref(), body.as_slice()),
            (Some("HIT"), &b"body of get"[..])
        );
    }

    #[test]
    fn disk_shows_the_upstream_cache_headers_or_hides_them() {
        let p = disk_plugin(json!({"hide_cache_headers": true}));
        let req = get("/hide");
        let ok = &[("cache-control", "max-age=60"), ("expires", "x")][..];
        let (_, _, _, _) = exchange(&p, &req, (200, ok, "x"));
        let mut ctx = PluginCtx::default();
        run(&p, &req, &mut ctx);
        let mut h = upstream_resp(200, ok);
        ctx.upstream_status = Some(200);
        upstream_response(&mut ctx, &h);
        p.header_filter(&req.info(), &mut h, &mut ctx);
        assert!(h.headers.get("cache-control").is_none());
        assert!(h.headers.get("expires").is_none());
    }

    #[test]
    fn disk_keeps_one_file_per_vary_variant() {
        let p = disk_plugin(json!({}));
        let mut fr = get("/v");
        fr.headers.insert("accept-language", "fr".parse().unwrap());
        let mut en = get("/v");
        en.headers.insert("accept-language", "en".parse().unwrap());
        let vary = &[("vary", "Accept-Language")][..];
        exchange(&p, &fr, (200, vary, "bonjour"));
        exchange(&p, &en, (200, vary, "hello"));
        let (s, _, body, _) = exchange(&p, &fr, (500, vary, "x"));
        assert_eq!(
            (s.as_deref(), body.as_slice()),
            (Some("HIT"), &b"bonjour"[..])
        );
        let (s, _, body, _) = exchange(&p, &en, (500, vary, "x"));
        assert_eq!(
            (s.as_deref(), body.as_slice()),
            (Some("HIT"), &b"hello"[..])
        );
    }

    #[test]
    fn purge_answers_are_typed_as_nginx_types_them() {
        for p in [memory_plugin(json!({})), disk_plugin(json!({}))] {
            exchange(&p, &get("/t"), (200, &[], "x"));
            let mut ctx = PluginCtx::default();
            match run(&p, &get_purge("/t"), &mut ctx) {
                Outcome::Reply(r) => {
                    assert_eq!(r.status, 200);
                    assert_eq!(
                        r.headers,
                        vec![("content-type".into(), "text/plain".into())]
                    );
                }
                Outcome::Continue => panic!("PURGE answers"),
            }
        }
    }

    #[test]
    fn directives_parse_as_apisix_parses_them() {
        let d = directives(Some("public, max-age=600, X=abc"));
        assert_eq!(d.get("public"), Some(&Dir::Flag));
        assert_eq!(d.get("max-age"), Some(&Dir::Num(600.0)));
        assert_eq!(d.get("x"), Some(&Dir::Str("abc".into())));
        assert_eq!(vary_list(Some("B, a")), Some(vec!["a".into(), "b".into()]));
        assert_eq!(vary_list(Some("a, *")), None);
        assert_eq!(entry_key("ab"), "2:ab");
    }
}
