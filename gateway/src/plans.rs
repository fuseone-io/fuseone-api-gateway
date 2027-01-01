// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Plan protection for streams that announce `api-plans`: the derived kinds
//! the control plane projects (`plan_manifests`, `plans`, `plan_access`),
//! read strictly and checked as one set, and the access lease that lets a
//! data plane admit calls to adhered APIs.

use arc_swap::ArcSwapOption;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use std::time::{Instant, SystemTime, UNIX_EPOCH};
use uuid::Uuid;

use policy::{CompiledPlan, Filter};

/// Headers a key can never come in (the backend keeps the same list).
const RESERVED_HEADERS: &[&str] = &[
    "authorization",
    "proxy-authorization",
    "cookie",
    "set-cookie",
    "host",
    "content-length",
    "content-type",
    "transfer-encoding",
    "connection",
    "keep-alive",
    "upgrade",
    "te",
    "trailer",
    "expect",
    "forwarded",
    "via",
    "origin",
    "referer",
    "user-agent",
    "accept",
    "x-real-ip",
    "x-request-id",
    "traceparent",
    "tracestate",
];
const RESERVED_PREFIXES: &[&str] = &[
    "x-forwarded-",
    "x-fuseone-",
    "cf-",
    "sec-",
    "access-control-",
];

/// A header name a key may come in: lowercase, not one the gateway or the
/// browser owns.
fn valid_key_header(h: &str) -> bool {
    let b = h.as_bytes();
    !b.is_empty()
        && b.len() <= 63
        && (b[0].is_ascii_lowercase() || b[0].is_ascii_digit())
        && b.iter()
            .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || *c == b'-')
        && !RESERVED_HEADERS.contains(&h)
        && !RESERVED_PREFIXES.iter().any(|p| h.starts_with(p))
}

pub mod call;
pub mod policy;

/// What a data plane announces when it enforces plans.
pub const CAPABILITY: &str = "api-plans";

/// Taken from the end of a lease: a call is admitted only while the clock
/// plus this margin is before the end.
pub const ADMISSION_MARGIN_MS: i64 = 60_000;

/// The most this node's clock may differ from the control plane's when a
/// lease arrives. Beyond it the error bound of the clock is unknown: the
/// lease is not taken until the clock is synchronized.
pub const MAX_CLOCK_ERROR_MS: i64 = 60_000;

/// The (control plane revision, access generation) a snapshot is of.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct Pair {
    pub revision: u64,
    pub generation: u64,
}

/// How a plan selects its callers.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Security {
    ApiKey,
    Keyless,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Status {
    Published,
    Deprecated,
}

/// What reaches the upstream in `Authorization`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum UpstreamAuthorization {
    Reserved,
    Passthrough,
}

#[derive(Debug, Clone, PartialEq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct PlanRef {
    pub plan_id: Uuid,
    pub revision: i64,
}

/// `plan_manifests`: one per API deployed in plans mode, even with no
/// effective plan (a deliberate closure).
#[derive(Debug, Clone, PartialEq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Manifest {
    pub id: Uuid,
    pub deployment_id: Uuid,
    pub deployment_revision: i64,
    pub key_header: String,
    pub key_query: Option<String>,
    pub upstream_authorization: UpstreamAuthorization,
    pub previous_key_headers: Vec<String>,
    pub filter: Value,
    pub plans: Vec<PlanRef>,
}

/// `plans`: one per deployed (plan, revision) still in force.
#[derive(Debug, Clone, PartialEq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Plan {
    pub id: Uuid,
    pub revision: i64,
    pub api_id: Uuid,
    pub security: Security,
    pub status: Status,
    pub filter: Value,
    pub flows: Value,
}

#[derive(Debug, Clone, PartialEq, Deserialize)]
#[serde(deny_unknown_fields)]
struct AccessRow {
    id: Uuid,
    plan_id: Uuid,
    application_id: Uuid,
    api_id: Uuid,
    keys: Vec<KeyRow>,
}

#[derive(Debug, Clone, PartialEq, Deserialize)]
#[serde(deny_unknown_fields)]
struct KeyRow {
    id: Uuid,
    verifier: String,
    not_before: String,
    not_after: Option<String>,
}

/// A key of an effective subscription, by the digest of the key.
#[derive(Debug, Clone, PartialEq)]
pub struct KeyEntry {
    pub id: Uuid,
    pub subscription: Uuid,
    pub application: Uuid,
    pub plan: Uuid,
    pub api: Uuid,
    /// Its interval, in ms since the epoch; the end is exclusive.
    pub not_before_ms: i64,
    pub not_after_ms: Option<i64>,
}

/// The plan kinds of one snapshot, checked as one set.
#[derive(Debug, Default)]
pub struct PlanSet {
    manifests: HashMap<Uuid, Manifest>,
    plans: HashMap<Uuid, Plan>,
    keys: HashMap<[u8; 32], KeyEntry>,
    compiled: HashMap<Uuid, CompiledPlan>,
    filters: HashMap<Uuid, Filter>,
}

/// The verifier the backend keeps of a key.
pub fn verifier_of(token: &str) -> String {
    format!("sha256:v1:{}", hex(&openssl::sha::sha256(token.as_bytes())))
}

fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}

fn digest_of(verifier: &str) -> Option<[u8; 32]> {
    let h = verifier.strip_prefix("sha256:v1:")?;
    if h.len() != 64
        || !h
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
    {
        return None;
    }
    let mut out = [0u8; 32];
    for (i, o) in out.iter_mut().enumerate() {
        *o = u8::from_str_radix(&h[2 * i..2 * i + 2], 16).ok()?;
    }
    Some(out)
}

/// Match the projector's RFC 3339 timestamps. Do not pass these through
/// the log parser's nanosecond epoch (overflow beyond 2262). Keep only
/// fully usable milliseconds at the two edges of a key's interval.
fn instant_ms(v: &str, start: bool) -> Option<i64> {
    let (_, time) = v.split_once('T')?;
    let fraction = time
        .split_once('.')
        .map(|(_, f)| f.bytes().take_while(u8::is_ascii_digit).count());
    if fraction.is_some_and(|n| !(1..=9).contains(&n)) {
        return None;
    }
    let parsed = chrono::DateTime::parse_from_rfc3339(v).ok()?;
    let ns = parsed.timestamp_subsec_nanos();
    if ns >= 1_000_000_000 {
        return None;
    }
    let ms = parsed.timestamp_millis();
    Some(ms + i64::from(start && !ns.is_multiple_of(1_000_000)))
}

fn rows<'a, T: Deserialize<'a>>(
    kind: &str,
    values: &'a [Value],
    errors: &mut Vec<String>,
) -> Vec<T> {
    values
        .iter()
        .enumerate()
        .filter_map(|(i, v)| {
            // Diagnostics are logged and reported. Serde errors and raw
            // identifiers can include arbitrary input, including secrets.
            T::deserialize(v)
                .map_err(|_| errors.push(format!("{kind} #{i}: invalid record")))
                .ok()
        })
        .collect()
}

impl PlanSet {
    /// Reads the three kinds and checks they hold together. Any error makes
    /// the whole set unusable; each names the kind it was found in.
    pub fn build(
        manifests: &[Value],
        plans: &[Value],
        access: &[Value],
    ) -> Result<PlanSet, Vec<String>> {
        Self::build_in(manifests, plans, access, "")
    }

    /// As `build`, with the plans' policies built for `environment`, which
    /// scopes their counters.
    pub fn build_in(
        manifests: &[Value],
        plans: &[Value],
        access: &[Value],
        environment: &str,
    ) -> Result<PlanSet, Vec<String>> {
        let mut errors = Vec::new();
        let mut set = PlanSet::default();
        let mut keyless = HashSet::new();
        for p in rows::<Plan>("plans", plans, &mut errors) {
            let id = p.id;
            if id.is_nil() || p.api_id.is_nil() || p.revision <= 0 {
                errors.push(format!("plans {id}: invalid identity or revision"));
            }
            if p.security == Security::Keyless
                && (p.status != Status::Published || !keyless.insert(p.api_id))
            {
                errors.push(format!("plans {id}: invalid or duplicate keyless plan"));
            }
            match CompiledPlan::build(&p, environment) {
                Ok(c) => {
                    set.compiled.insert(id, c);
                }
                Err(e) => errors.push(format!("plans {id}: {e}")),
            }
            if set.plans.insert(id, p).is_some() {
                errors.push(format!("plans {id}: listed twice"));
            }
        }
        let mut referenced = HashSet::new();
        let mut deployments = HashSet::new();
        for m in rows::<Manifest>("plan_manifests", manifests, &mut errors) {
            let id = m.id;
            if id.is_nil()
                || m.deployment_id.is_nil()
                || m.deployment_revision <= 0
                || !deployments.insert(m.deployment_id)
            {
                errors.push(format!(
                    "plan_manifests {id}: invalid deployment identity or revision"
                ));
            }
            // The P1 writer currently accepts only this source.
            if m.key_header != "apikey" || m.key_query.is_some() {
                errors.push(format!(
                    "plan_manifests {id}: unsupported credential source"
                ));
            }
            let mut previous = HashSet::new();
            if m.previous_key_headers.len() > 8
                || !m.previous_key_headers.iter().all(|h| {
                    valid_key_header(h) && *h != m.key_header && previous.insert(h.as_str())
                })
            {
                errors.push(format!("plan_manifests {id}: invalid previous key header"));
            }
            match Filter::parse(&m.filter, "filter") {
                Ok(Some(f)) => {
                    set.filters.insert(id, f);
                }
                Ok(None) => {}
                Err(e) => errors.push(format!("plan_manifests {id}: {e}")),
            }
            for r in &m.plans {
                match set.plans.get(&r.plan_id) {
                    None => errors.push(format!(
                        "plan_manifests {id}: plan {} is not in the set",
                        r.plan_id
                    )),
                    Some(p) if p.api_id != id => {
                        errors.push(format!("plan_manifests {id}: plan of another API"))
                    }
                    Some(p) if p.revision != r.revision => errors.push(format!(
                        "plan_manifests {id}: plan {} is at revision {}, not {}",
                        r.plan_id, p.revision, r.revision
                    )),
                    Some(_) => {}
                }
                if !referenced.insert(r.plan_id) {
                    errors.push(format!(
                        "plan_manifests {id}: plan {} named twice",
                        r.plan_id
                    ));
                }
            }
            if set.manifests.insert(id, m).is_some() {
                errors.push(format!("plan_manifests {id}: listed twice"));
            }
        }
        for (id, p) in &set.plans {
            if !set.manifests.contains_key(&p.api_id) || !referenced.contains(id) {
                errors.push(format!("plans {id}: in no manifest of its API"));
            }
        }
        let mut subscriptions = HashSet::new();
        let mut applications = HashSet::new();
        let mut key_ids = HashSet::new();
        for a in rows::<AccessRow>("plan_access", access, &mut errors) {
            let id = a.id;
            if id.is_nil()
                || a.application_id.is_nil()
                || !subscriptions.insert(id)
                || !applications.insert((a.api_id, a.application_id))
            {
                errors.push(format!(
                    "plan_access {id}: invalid or repeated subscription"
                ));
            }
            let Some(plan) = set.plans.get(&a.plan_id) else {
                errors.push(format!(
                    "plan_access {id}: plan {} is not in the set",
                    a.plan_id
                ));
                continue;
            };
            if plan.api_id != a.api_id {
                errors.push(format!("plan_access {id}: not of the API of its plan"));
                continue;
            }
            if plan.security != Security::ApiKey {
                errors.push(format!("plan_access {id}: its plan takes no key"));
                continue;
            }
            for k in a.keys {
                if k.id.is_nil() || !key_ids.insert(k.id) {
                    errors.push(format!("plan_access {id}: invalid or repeated key id"));
                }
                let Some(digest) = digest_of(&k.verifier) else {
                    errors.push(format!(
                        "plan_access {id}: key {}: not a sha256:v1 verifier",
                        k.id
                    ));
                    continue;
                };
                let Some(not_before_ms) = instant_ms(&k.not_before, true) else {
                    errors.push(format!(
                        "plan_access {id}: key {}: not_before is not an RFC 3339 time",
                        k.id
                    ));
                    continue;
                };
                let not_after_ms = match k.not_after.as_deref().map(|v| instant_ms(v, false)) {
                    None => None,
                    Some(Some(t)) if t > not_before_ms => Some(t),
                    Some(Some(_)) => {
                        errors.push(format!(
                            "plan_access {id}: key {}: ends before it starts",
                            k.id
                        ));
                        continue;
                    }
                    Some(None) => {
                        errors.push(format!(
                            "plan_access {id}: key {}: not_after is not an RFC 3339 time",
                            k.id
                        ));
                        continue;
                    }
                };
                let entry = KeyEntry {
                    id: k.id,
                    subscription: id,
                    application: a.application_id,
                    plan: a.plan_id,
                    api: a.api_id,
                    not_before_ms,
                    not_after_ms,
                };
                if set.keys.insert(digest, entry).is_some() {
                    errors.push(format!(
                        "plan_access {id}: key {}: the same key is listed twice",
                        k.id
                    ));
                }
            }
        }
        if errors.is_empty() {
            Ok(set)
        } else {
            Err(errors)
        }
    }

    pub fn manifest(&self, api: &Uuid) -> Option<&Manifest> {
        self.manifests.get(api)
    }

    pub fn plan(&self, id: &Uuid) -> Option<&Plan> {
        self.plans.get(id)
    }

    /// The plan's filter and flows, as built.
    pub fn compiled(&self, plan: &Uuid) -> Option<&CompiledPlan> {
        self.compiled.get(plan)
    }

    /// The mandatory filter of an API, if it has one.
    pub fn api_filter(&self, api: &Uuid) -> Option<&Filter> {
        self.filters.get(api)
    }

    /// The effective key a caller presented, by its digest.
    pub fn key(&self, token: &str) -> Option<&KeyEntry> {
        self.keys.get(&openssl::sha::sha256(token.as_bytes()))
    }
}

/// An access lease as the control plane grants it.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct Grant {
    pub environment_id: String,
    pub config_revision: u64,
    pub access_generation: u64,
    pub issued_at_unix_ms: i64,
    pub not_after_unix_ms: i64,
}

impl Grant {
    pub fn pair(&self) -> Pair {
        Pair {
            revision: self.config_revision,
            generation: self.access_generation,
        }
    }
}

/// A lease this node took: the grant, and the monotonic bound that counts
/// from when it was taken.
#[derive(Debug)]
pub struct Lease {
    grant: Grant,
    /// When it was taken, on the wall clock (ms) and the monotonic one.
    taken_at_ms: i64,
    taken: Instant,
    /// How long after `taken` it lasts, in ms.
    budget_ms: i64,
    // Suspend-inclusive time on Linux. This anchor survives a process
    // restart within the same boot, unlike std::time::Instant.
    pub(crate) boot_ms: Option<i64>,
}

pub fn wall_ms() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_millis() as i64)
}

#[cfg(target_os = "linux")]
pub(crate) fn boot_ms() -> Option<i64> {
    let mut stamp = libc::timespec {
        tv_sec: 0,
        tv_nsec: 0,
    };
    // SAFETY: stamp is a valid writable timespec for this synchronous call.
    if unsafe { libc::clock_gettime(libc::CLOCK_BOOTTIME, &mut stamp) } != 0 {
        return None;
    }
    i64::try_from(i128::from(stamp.tv_sec) * 1000 + i128::from(stamp.tv_nsec) / 1_000_000).ok()
}

#[cfg(not(target_os = "linux"))]
pub(crate) fn boot_ms() -> Option<i64> {
    None
}

impl Lease {
    /// A lease just received from the control plane. Refused when this
    /// clock is further from the control plane's than the bound.
    pub fn live(grant: Grant, now_ms: i64, now: Instant) -> Result<Lease, String> {
        let duration = grant
            .not_after_unix_ms
            .checked_sub(grant.issued_at_unix_ms)
            .filter(|n| (300_000..=86_400_000).contains(n))
            .ok_or("invalid offline window")?;
        if grant.issued_at_unix_ms <= 0
            || now_ms.abs_diff(grant.issued_at_unix_ms) > MAX_CLOCK_ERROR_MS as u64
        {
            return Err("synchronize the clock before taking this lease".into());
        }
        if Uuid::parse_str(&grant.environment_id)
            .ok()
            .is_none_or(|id| id.is_nil() || id.to_string() != grant.environment_id)
        {
            return Err("invalid lease environment".into());
        }
        let budget_ms = duration.min(grant.not_after_unix_ms.saturating_sub(now_ms));
        Ok(Lease {
            grant,
            taken_at_ms: now_ms,
            taken: now,
            budget_ms,
            boot_ms: boot_ms(),
        })
    }

    // Reconstruct the original budget, including the observed skew at
    // receipt. The cache reader also requires a matching boot and subtracts
    // elapsed boot time below. An old cache with wall time alone cannot grant.
    pub(crate) fn cached(
        grant: Grant,
        received_ms: i64,
        now_ms: i64,
        now: Instant,
    ) -> Result<Lease, String> {
        if now_ms < received_ms {
            return Err("clock before lease receipt".into());
        }
        let mut l = Self::live(grant, received_ms, now)?;
        l.budget_ms = l
            .budget_ms
            .saturating_sub(now_ms.saturating_sub(received_ms));
        Ok(l)
    }

    pub(crate) fn resume(
        grant: Grant,
        received_ms: i64,
        receipt_boot_ms: i64,
    ) -> Result<Self, String> {
        let now_ms = wall_ms();
        let mut l = Self::cached(grant, received_ms, now_ms, Instant::now())?;
        let elapsed = l
            .boot_ms
            .and_then(|current| current.checked_sub(receipt_boot_ms))
            .filter(|v| *v >= 0)
            .ok_or("boot time unavailable")?;
        let wall = now_ms.saturating_sub(received_ms);
        if wall.abs_diff(elapsed) > MAX_CLOCK_ERROR_MS as u64 {
            return Err("clock discontinuity".into());
        }
        l.budget_ms = l
            .budget_ms
            .saturating_sub(elapsed.saturating_sub(wall).max(0));
        if !l.admits_now() {
            return Err("cached lease expired".into());
        }
        Ok(l)
    }

    pub fn grant(&self) -> &Grant {
        &self.grant
    }

    /// When it was received, on the wall clock (ms).
    pub fn received_at_ms(&self) -> i64 {
        self.taken_at_ms
    }

    /// Whether a new call is admitted at this time: before the end less the
    /// margin, by the wall clock and by the time since it was taken.
    pub fn admits(&self, now_ms: i64, now: Instant) -> bool {
        let elapsed = now.saturating_duration_since(self.taken).as_millis() as i64;
        now_ms.saturating_add(ADMISSION_MARGIN_MS) < self.grant.not_after_unix_ms
            && elapsed.saturating_add(ADMISSION_MARGIN_MS) < self.budget_ms
    }

    pub fn admits_now(&self) -> bool {
        self.admits_at(wall_ms())
    }

    /// As `admits_now`, with the wall clock read as `now_ms`.
    pub fn admits_at(&self, now_ms: i64) -> bool {
        self.admits(now_ms, Instant::now())
            && self.boot_ms.is_none_or(|start| {
                boot_ms().is_some_and(|current| {
                    current >= start
                        && current
                            .saturating_sub(start)
                            .saturating_add(ADMISSION_MARGIN_MS)
                            < self.budget_ms
                })
            })
    }
}

/// What a compiled snapshot knows of plans.
#[derive(Debug)]
pub enum PlanState {
    /// The snapshot carries no plan kinds.
    Absent,
    Ready(Box<PlanSet>),
    /// The plan kinds do not hold together: nothing they protect is served.
    Broken,
}

/// The plan state of a compiled snapshot and the lease of its pair, which
/// a renewal replaces without a new build.
#[derive(Debug)]
pub struct Access {
    pair: Option<Pair>,
    state: PlanState,
    lease: ArcSwapOption<Lease>,
    /// The environment the snapshot is of (empty when not known).
    environment: String,
}

impl Default for Access {
    fn default() -> Self {
        Access {
            pair: None,
            state: PlanState::Absent,
            lease: ArcSwapOption::empty(),
            environment: String::new(),
        }
    }
}

impl Access {
    pub fn compile(s: &crate::config::Snapshot, warnings: &mut Vec<String>) -> Access {
        let state = match (&s.plan_manifests, &s.plans, &s.plan_access) {
            (None, None, None) => PlanState::Absent,
            (Some(m), Some(p), Some(a)) => {
                match PlanSet::build_in(m, p, a, &s.access_environment) {
                    Ok(set) if s.plan_errors.is_empty() => PlanState::Ready(Box::new(set)),
                    Ok(_) => {
                        warnings.extend(s.plan_errors.iter().cloned());
                        PlanState::Broken
                    }
                    Err(mut errors) => {
                        errors.extend(s.plan_errors.iter().cloned());
                        warnings.extend(errors);
                        PlanState::Broken
                    }
                }
            }
            _ => {
                warnings.push("plan kinds: the snapshot holds only some of them".into());
                PlanState::Broken
            }
        };
        Access {
            pair: s.access_pair,
            state,
            lease: ArcSwapOption::empty(),
            environment: s.access_environment.clone(),
        }
    }

    pub fn pair(&self) -> Option<Pair> {
        self.pair
    }

    pub fn environment(&self) -> &str {
        &self.environment
    }

    pub fn state(&self) -> &PlanState {
        &self.state
    }

    /// Whether the plan set is whole.
    pub fn ready(&self) -> bool {
        matches!(self.state, PlanState::Ready(_))
    }

    /// Installs `lease` when it is of this snapshot's pair (or clears it).
    /// Returns whether it was installed.
    pub fn install(&self, lease: Option<Arc<Lease>>) -> bool {
        match lease {
            Some(l) if !self.ready() || Some(l.grant.pair()) != self.pair => false,
            l => {
                self.lease.store(l);
                true
            }
        }
    }

    pub fn lease(&self) -> Option<Arc<Lease>> {
        self.lease.load_full()
    }

    /// Whether a new call to an adhered API is admitted now: a whole plan
    /// set and a lease of its pair still in force.
    pub fn admits_now(&self) -> bool {
        self.ready() && self.lease.load().as_ref().is_some_and(|l| l.admits_now())
    }

    /// A plan of the set, as built.
    pub fn compiled(&self, plan: &Uuid) -> Option<&CompiledPlan> {
        match &self.state {
            PlanState::Ready(set) => set.compiled(plan),
            _ => None,
        }
    }

    /// As `admits_now`, with the wall clock read as `now_ms`.
    pub fn admits_at(&self, now_ms: i64) -> bool {
        self.ready()
            && self
                .lease
                .load()
                .as_ref()
                .is_some_and(|l| l.admits_at(now_ms))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::{json, Value};
    use std::time::{Duration, Instant};

    const API: &str = "00000000-0000-4000-8000-0000000000a1";
    const OTHER_API: &str = "00000000-0000-4000-8000-0000000000a2";
    const GOLD: &str = "00000000-0000-4000-8000-0000000000b1";
    const FREE: &str = "00000000-0000-4000-8000-0000000000b2";
    const SUB: &str = "00000000-0000-4000-8000-0000000000c1";
    const APP: &str = "00000000-0000-4000-8000-0000000000d1";
    const KEY: &str = "00000000-0000-4000-8000-0000000000e1";
    const DEPLOYMENT: &str = "00000000-0000-4000-8000-0000000000f1";
    const TOKEN: &str = "fo_example-token";
    // sha256("fo_example-token"), as the backend's PlanKeyVerifier writes it.
    const VERIFIER: &str =
        "sha256:v1:751b4e0bfbb063f7d5336c6a4420d101cdf1a196fba4659098e279a54aee2ffa";

    fn manifest(api: &str, plans: &[(&str, i64)]) -> Value {
        json!({"id": api, "deployment_id": DEPLOYMENT, "deployment_revision": 7,
            "key_header": "apikey", "key_query": null, "upstream_authorization": "reserved",
            "previous_key_headers": [], "filter": null,
            "plans": plans.iter().map(|(p, r)| json!({"plan_id": p, "revision": r})).collect::<Vec<_>>()})
    }

    fn plan(id: &str, revision: i64, api: &str, security: &str) -> Value {
        json!({"id": id, "revision": revision, "api_id": api, "security": security,
            "status": "published", "filter": null, "flows": []})
    }

    fn access(plan: &str, api: &str, verifier: &str) -> Value {
        json!({"id": SUB, "plan_id": plan, "application_id": APP, "api_id": api,
            "keys": [{"id": KEY, "verifier": verifier,
                "not_before": "2026-12-01T00:00:00Z", "not_after": "2027-01-01T00:00:00.5Z"}]})
    }

    fn whole() -> (Vec<Value>, Vec<Value>, Vec<Value>) {
        (
            vec![manifest(API, &[(GOLD, 3), (FREE, 1)])],
            vec![plan(GOLD, 3, API, "api_key"), plan(FREE, 1, API, "keyless")],
            vec![access(GOLD, API, VERIFIER)],
        )
    }

    fn build(m: &[Value], p: &[Value], a: &[Value]) -> Result<PlanSet, Vec<String>> {
        PlanSet::build(m, p, a)
    }

    fn uuid(s: &str) -> uuid::Uuid {
        s.parse().unwrap()
    }

    #[test]
    fn the_verifier_is_the_one_the_backend_writes() {
        assert_eq!(verifier_of(TOKEN), VERIFIER);
    }

    #[test]
    fn a_whole_set_indexes_manifests_and_keys() {
        let (m, p, a) = whole();
        let set = build(&m, &p, &a).unwrap();
        let manifest = set.manifest(&uuid(API)).unwrap();
        assert_eq!(manifest.key_header, "apikey");
        assert_eq!(manifest.deployment_revision, 7);
        assert_eq!(manifest.plans.len(), 2);
        assert!(set.manifest(&uuid(OTHER_API)).is_none());
        let key = set.key(TOKEN).unwrap();
        assert_eq!(
            (key.subscription, key.plan, key.api),
            (uuid(SUB), uuid(GOLD), uuid(API))
        );
        assert_eq!(key.not_before_ms, 1_796_083_200_000);
        assert_eq!(key.not_after_ms, Some(1_798_761_600_500));
        assert!(set.key("fo_other").is_none());
        assert_eq!(set.plan(&uuid(FREE)).unwrap().security, Security::Keyless);
    }

    #[test]
    fn a_manifest_with_no_plans_is_a_deliberate_closure() {
        let set = build(&[manifest(API, &[])], &[], &[]).unwrap();
        assert!(set.manifest(&uuid(API)).unwrap().plans.is_empty());
    }

    #[test]
    fn a_key_without_an_end_stays_open_ended() {
        let mut a = access(GOLD, API, VERIFIER);
        a["keys"][0]["not_after"] = Value::Null;
        let (m, p, _) = whole();
        let set = build(&m, &p, &[a]).unwrap();
        assert_eq!(set.key(TOKEN).unwrap().not_after_ms, None);
    }

    /// Each inconsistency makes the whole set unusable, and is named by
    /// the kind it was found in.
    #[test]
    fn an_inconsistent_set_is_refused_whole() {
        type Change = fn(&mut Vec<Value>, &mut Vec<Value>, &mut Vec<Value>);
        let cases: &[(&str, Change, &str)] = &[
            (
                "plan absent",
                |_, p, _| {
                    p.remove(1);
                },
                "plan_manifests ",
            ),
            (
                "other revision",
                |_, p, _| p[0]["revision"] = json!(4),
                "plan_manifests ",
            ),
            (
                "plan of another API",
                |_, p, _| p[0]["api_id"] = json!(OTHER_API),
                "plans ",
            ),
            (
                "plan in no manifest",
                |_, p, _| {
                    p.push(plan(
                        "00000000-0000-4000-8000-0000000000b9",
                        1,
                        API,
                        "keyless",
                    ))
                },
                "plans ",
            ),
            (
                "unknown security",
                |_, p, _| p[1]["security"] = json!("oauth2"),
                "plans ",
            ),
            (
                "closed plan",
                |_, p, _| p[1]["status"] = json!("closed"),
                "plans ",
            ),
            (
                "access to an absent plan",
                |_, _, a| a[0]["plan_id"] = json!("00000000-0000-4000-8000-0000000000b9"),
                "plan_access ",
            ),
            (
                "access of another API",
                |_, _, a| a[0]["api_id"] = json!(OTHER_API),
                "plan_access ",
            ),
            (
                "access to a keyless plan",
                |_, _, a| a[0]["plan_id"] = json!(FREE),
                "plan_access ",
            ),
            (
                "bad verifier",
                |_, _, a| a[0]["keys"][0]["verifier"] = json!("sha256:v1:zz"),
                "plan_access ",
            ),
            (
                "other scheme",
                |_, _, a| {
                    a[0]["keys"][0]["verifier"] = json!("sha512:v1:".to_string() + &"0".repeat(64))
                },
                "plan_access ",
            ),
            (
                "date without time",
                |_, _, a| a[0]["keys"][0]["not_before"] = json!("2026-12-01"),
                "plan_access ",
            ),
            (
                "time without zone",
                |_, _, a| a[0]["keys"][0]["not_before"] = json!("2026-12-01T00:00:00"),
                "plan_access ",
            ),
            (
                "empty interval",
                |_, _, a| a[0]["keys"][0]["not_after"] = json!("2026-12-01T00:00:00Z"),
                "plan_access ",
            ),
            (
                "same key twice",
                |_, _, a| {
                    let mut b = a[0].clone();
                    b["id"] = json!("00000000-0000-4000-8000-0000000000c2");
                    a.push(b);
                },
                "plan_access ",
            ),
            (
                "manifest twice",
                |m, _, _| m.push(m[0].clone()),
                "plan_manifests ",
            ),
            (
                "no key header",
                |m, _, _| m[0]["key_header"] = json!(""),
                "plan_manifests ",
            ),
            (
                "unknown upstream authorization",
                |m, _, _| m[0]["upstream_authorization"] = json!("forward"),
                "plan_manifests ",
            ),
            (
                "unknown field",
                |m, _, _| m[0]["extra"] = json!(true),
                "plan_manifests ",
            ),
            (
                "missing field",
                |_, p, _| {
                    p[0].as_object_mut().unwrap().remove("security");
                },
                "plans ",
            ),
            ("not an object", |_, _, a| a[0] = json!(5), "plan_access "),
        ];
        for (name, change, prefix) in cases {
            let (mut m, mut p, mut a) = whole();
            change(&mut m, &mut p, &mut a);
            let errors = build(&m, &p, &a)
                .err()
                .unwrap_or_else(|| panic!("{name}: accepted"));
            assert!(
                errors.iter().any(|e| e.starts_with(prefix)),
                "{name}: {errors:?}"
            );
        }
    }

    fn grant(issued: i64, not_after: i64) -> Grant {
        Grant {
            environment_id: "00000000-0000-4000-8000-00000000e001".into(),
            config_revision: 7,
            access_generation: 3,
            issued_at_unix_ms: issued,
            not_after_unix_ms: not_after,
        }
    }

    const T: i64 = 1_798_000_000_000;
    const MIN: i64 = 60_000;

    #[test]
    fn a_lease_admits_until_the_margin_before_its_end() {
        let now = Instant::now();
        let lease = Lease::live(grant(T, T + 5 * MIN), T, now).unwrap();
        assert!(lease.admits(T, now));
        assert!(lease.admits(T + 4 * MIN - 1, now));
        // The end is exclusive and the margin is taken from it.
        assert!(!lease.admits(T + 4 * MIN, now));
        assert!(!lease.admits(T + 6 * MIN, now));
    }

    #[test]
    fn the_monotonic_clock_bounds_a_wall_clock_set_back() {
        let at = Instant::now();
        let lease = Lease::live(grant(T, T + 5 * MIN), T, at).unwrap();
        let later = at + Duration::from_millis((4 * MIN) as u64);
        // The wall clock went back a minute: time since receipt still counts.
        assert!(!lease.admits(T + 3 * MIN, later));
        assert!(lease.admits(T + 3 * MIN, later - Duration::from_millis(1)));
    }

    #[test]
    fn a_clock_off_by_more_than_the_margin_takes_no_lease() {
        let now = Instant::now();
        for local in [T - MIN - 1, T + MIN + 1] {
            assert!(
                Lease::live(grant(T, T + 5 * MIN), local, now).is_err(),
                "{local}"
            );
        }
        for local in [T - MIN, T + MIN] {
            assert!(
                Lease::live(grant(T, T + 5 * MIN), local, now).is_ok(),
                "{local}"
            );
        }
    }

    #[test]
    fn a_lease_ending_before_it_starts_is_refused() {
        let now = Instant::now();
        assert!(Lease::live(grant(T, T), T, now).is_err());
        assert!(Lease::live(grant(T, T - 1), T, now).is_err());
    }

    #[test]
    fn a_cached_lease_counts_from_the_wall_clock_and_refuses_one_set_back() {
        let now = Instant::now();
        let g = grant(T, T + 5 * MIN);
        let lease = Lease::cached(g.clone(), T + 10, T + MIN, now).unwrap();
        assert!(lease.admits(T + MIN, now));
        assert!(!lease.admits(T + MIN, now + Duration::from_millis((3 * MIN) as u64)));
        assert!(!lease.admits(T + 4 * MIN, now));
        // Earlier than when it was received: the clock cannot be trusted.
        assert!(Lease::cached(g, T + 10, T + 9, now).is_err());
    }

    fn snapshot(
        kinds: Option<(Vec<Value>, Vec<Value>, Vec<Value>)>,
        pair: Option<Pair>,
    ) -> crate::config::Snapshot {
        let mut s = crate::config::Snapshot::default();
        if let Some((m, p, a)) = kinds {
            s.plan_manifests = Some(m);
            s.plans = Some(p);
            s.plan_access = Some(a);
        }
        s.access_pair = pair;
        s
    }

    const PAIR: Pair = Pair {
        revision: 7,
        generation: 3,
    };

    #[test]
    fn access_takes_only_a_lease_of_its_pair() {
        let mut warnings = Vec::new();
        let access = Access::compile(&snapshot(Some(whole()), Some(PAIR)), &mut warnings);
        assert!(warnings.is_empty(), "{warnings:?}");
        assert!(matches!(access.state(), PlanState::Ready(_)));
        let now = Instant::now();
        let mut other = grant(T, T + 5 * MIN);
        other.access_generation = 2;
        assert!(!access.install(Some(Arc::new(Lease::live(other, T, now).unwrap()))));
        assert!(access.lease().is_none());
        assert!(access.install(Some(Arc::new(
            Lease::live(grant(T, T + 5 * MIN), T, now).unwrap()
        ))));
        assert!(access.lease().is_some());
        assert!(access.install(None));
        assert!(access.lease().is_none());
    }

    #[test]
    fn access_without_plan_kinds_is_absent_and_a_partial_set_is_broken() {
        let mut warnings = Vec::new();
        let access = Access::compile(&snapshot(None, None), &mut warnings);
        assert!(matches!(access.state(), PlanState::Absent));
        assert!(warnings.is_empty());

        let mut s = snapshot(Some(whole()), Some(PAIR));
        s.plan_access = None;
        let access = Access::compile(&s, &mut warnings);
        assert!(matches!(access.state(), PlanState::Broken));
        assert!(
            warnings.iter().any(|w| w.starts_with("plan ")),
            "{warnings:?}"
        );

        let mut warnings = Vec::new();
        let (m, mut p, a) = whole();
        p.remove(0);
        let access = Access::compile(&snapshot(Some((m, p, a)), Some(PAIR)), &mut warnings);
        assert!(matches!(access.state(), PlanState::Broken));
        assert!(!warnings.is_empty());
    }

    #[test]
    fn review_does_not_restore_a_clock_budget_on_restart() {
        let now = Instant::now();
        let g = grant(T, T + 5 * MIN);
        // A clock 60s behind at receipt. After 239s of real time the
        // original monotonic limit allows at most one further second.
        let cached = Lease::cached(g, T - MIN, T + 179_000, now).unwrap();
        assert!(!cached.admits(T + 180_000, now + Duration::from_secs(1)));
    }

    #[test]
    fn review_clock_rejects_unbounded_windows_and_overflow() {
        let now = Instant::now();
        for end in [T + 299_999, T + 86_400_001, i64::MAX] {
            assert!(
                Lease::live(grant(T, end), T, now).is_err(),
                "accepted {end}"
            );
        }
        assert!(Lease::live(grant(i64::MIN, i64::MAX), T, now).is_err());
    }

    #[test]
    fn review_key_intervals_do_not_round_the_start_down() {
        let (m, p, mut a) = whole();
        a[0]["keys"][0]["not_before"] = json!("2026-12-01T00:00:00.000900Z");
        let set = build(&m, &p, &a).unwrap();
        assert_eq!(set.key(TOKEN).unwrap().not_before_ms, 1_796_083_200_001);
    }

    #[test]
    fn review_key_times_require_a_real_date_and_offset() {
        for bad in [
            "2026-02-31T00:00:00Z",
            "2026-01-01T01:00:00+24:70",
            "2026-01-01T01:00:00.123456789xZ",
        ] {
            let (m, p, mut a) = whole();
            a[0]["keys"][0]["not_before"] = json!(bad);
            assert!(build(&m, &p, &a).is_err(), "accepted {bad}");
        }
        // The database can return years outside the i64 nanosecond range.
        let (m, p, mut a) = whole();
        a[0]["keys"][0]["not_after"] = json!("2400-01-01T00:00:00Z");
        assert!(build(&m, &p, &a).is_ok());
    }

    #[test]
    fn review_plan_identity_and_cardinality() {
        type Change = fn(&mut Vec<Value>, &mut Vec<Value>, &mut Vec<Value>);
        let cases: &[(&str, Change)] = &[
            ("null pairs", |m, p, a| {
                m[0]["plans"] = Value::Null;
                p.clear();
                a.clear();
            }),
            ("zero revision", |m, p, _| {
                m[0]["plans"][0]["revision"] = json!(0);
                p[0]["revision"] = json!(0);
            }),
            ("zero deployment revision", |m, _, _| {
                m[0]["deployment_revision"] = json!(0)
            }),
            ("bad header", |m, _, _| {
                m[0]["key_header"] = json!(" api/key ")
            }),
            ("keyless deprecated", |_, p, _| {
                p[1]["status"] = json!("deprecated")
            }),
            ("two keyless", |_, p, a| {
                p[0]["security"] = json!("keyless");
                a.clear();
            }),
            ("same subscription twice", |_, _, a| {
                let mut row = a[0].clone();
                row["keys"] = json!([]);
                a.push(row);
            }),
            ("same key id twice", |_, _, a| {
                let mut key = a[0]["keys"][0].clone();
                key["verifier"] = json!(verifier_of("second"));
                a[0]["keys"].as_array_mut().unwrap().push(key);
            }),
        ];
        let mut accepted = Vec::new();
        for (name, change) in cases {
            let (mut m, mut p, mut a) = whole();
            change(&mut m, &mut p, &mut a);
            if build(&m, &p, &a).is_ok() {
                accepted.push(name);
            }
        }
        assert!(accepted.is_empty(), "accepted {accepted:?}");
    }

    #[test]
    fn review_invalid_values_are_not_echoed_in_reports() {
        let (m, mut p, a) = whole();
        p[0]["security"] = json!("test-private-marker");
        let errors = build(&m, &p, &a).unwrap_err();
        assert!(!errors.join(" ").contains("test-private-marker"));
    }
}
