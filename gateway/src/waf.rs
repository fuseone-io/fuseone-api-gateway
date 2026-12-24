// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Web application firewall (spike): SecLang rules, such as the OWASP Core
//! Rule Set, run by the Rust Coraza engine on the requests bound to a
//! profile, after the route is found and before any plugin.
//!
//! The gateway has one rule set (`--waf-rules`). A profile
//! ([`WafProfile`]) tunes it: mode, paranoia level, groups and rules left
//! out, exceptions. A profile names the routes and services it inspects;
//! platform flows bind one with a `waf` entry among their plugins,
//! `{"profile": "<id>"}`. A flow's binding wins and cannot be turned off; a
//! route's applies otherwise, then its service's. Requests bound to none are
//! not inspected, at no cost. Bindings live in the profiles, a resource
//! only fuseone-gw has, so routes and services stay as APISIX writes them.
//!
//! The request line and headers are inspected first; the body, up to the
//! profile's limit, after them. Responses are inspected when the profile
//! says so, for detection only: their headers have reached the client by
//! the time their rules run.

use crate::config::WafProfile;
use coraza::config::WafConfig;
use coraza::seclang::Parser;
use coraza::transaction::Transaction;
use std::cell::RefCell;
use std::collections::{HashMap, HashSet};
use std::fs::{File, OpenOptions};
use std::io::Write;
use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, PoisonError, RwLock, Weak};

/// What the gateway does with a request the rules interrupt.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Mode {
    /// Log the rules it matched and let it through.
    Detect,
    /// Answer with the interrupting rule's status.
    Block,
}

/// The rule set's settings.
#[derive(Debug, Clone)]
pub struct Options {
    /// SecLang file; its `Include`s are read relative to the working directory.
    pub rules: PathBuf,
    /// Where to write Coraza's error log lines (one per logged rule match),
    /// with the `X-CRS-Test` marker of each request before its lines, as the
    /// CRS test runner (go-ftw) reads them.
    pub error_log: Option<PathBuf>,
}

/// The gateway's rule set, which profiles compile.
pub struct RuleSet {
    rules: PathBuf,
    error_log: Option<Arc<Mutex<File>>>,
    /// What each profile definition of the last snapshot compiled to, so
    /// that a reload compiles only the profiles whose rules changed.
    known: Mutex<HashMap<Key, Known>>,
    compiles: AtomicUsize,
}

impl RuleSet {
    pub fn new(options: &Options) -> Result<Self, String> {
        let error_log = match &options.error_log {
            Some(path) => Some(Arc::new(Mutex::new(open_log(path)?))),
            None => None,
        };
        Ok(RuleSet {
            rules: options.rules.clone(),
            error_log,
            known: Mutex::new(HashMap::new()),
            compiles: AtomicUsize::new(0),
        })
    }

    /// How many profiles it has compiled.
    pub fn compiles(&self) -> usize {
        self.compiles.load(Ordering::Relaxed)
    }

    /// How many profile definitions it remembers.
    #[cfg(test)]
    pub(crate) fn known(&self) -> usize {
        self.known
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .len()
    }

    fn compile(
        &self,
        p: &WafProfile,
        key: Key,
        known: &mut HashMap<Key, Known>,
    ) -> Result<Arc<Waf>, String> {
        self.compiles.fetch_add(1, Ordering::Relaxed);
        match Waf::try_load(self, p) {
            Ok(waf) => {
                let waf = Arc::new(waf);
                known.insert(key, Known::Compiled(Arc::downgrade(&waf)));
                Ok(waf)
            }
            Err(LoadError::Profile(e)) => {
                known.insert(key, Known::Failed(e.clone()));
                Err(e)
            }
            Err(LoadError::RuleFile(e)) => {
                // A failed read says nothing about the profile. Retry on
                // the next snapshot, even if its definition is unchanged.
                known.remove(&key);
                Err(e)
            }
        }
    }

    /// The engine of `p`: the one compiled from the same rules if a
    /// snapshot still uses it, else a new one.
    fn engine(&self, p: &WafProfile) -> Result<Arc<Waf>, String> {
        let key = Key::of(p);
        let mut known = self.known.lock().unwrap_or_else(PoisonError::into_inner);
        match known.get(&key) {
            Some(Known::Compiled(waf)) => {
                if let Some(waf) = waf.upgrade() {
                    return Ok(waf);
                }
            }
            Some(Known::Failed(e)) => return Err(e.clone()),
            None => {}
        }
        self.compile(p, key, &mut known)
    }

    /// Whether `p` compiles, compiling it only if its rules are new. Its
    /// engine is not kept.
    fn check(&self, p: &WafProfile) -> Result<(), String> {
        let key = Key::of(p);
        let mut known = self.known.lock().unwrap_or_else(PoisonError::into_inner);
        match known.get(&key) {
            Some(Known::Compiled(_)) => Ok(()),
            Some(Known::Failed(e)) => Err(e.clone()),
            None => self.compile(p, key, &mut known).map(drop),
        }
    }

    /// Forgets the definitions not among `profiles`.
    fn keep(&self, profiles: &[WafProfile]) {
        let keys: HashSet<Key> = profiles.iter().map(Key::of).collect();
        self.known
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .retain(|k, _| keys.contains(k));
    }
}

/// What makes a profile's engine: every field but its labels and what it
/// binds.
#[derive(Debug, Clone, PartialEq, Eq, Hash)]
struct Key {
    id: String,
    mode: Option<String>,
    paranoia_level: Option<u8>,
    exclude: Vec<u16>,
    remove_rules: Vec<String>,
    response: bool,
    body_limit: Option<usize>,
    directives: Option<String>,
}

impl Key {
    fn of(p: &WafProfile) -> Key {
        // no `..`: a new field has to be placed in the key or out of it
        let WafProfile {
            id,
            name: _,
            desc: _,
            mode,
            paranoia_level,
            exclude,
            remove_rules,
            response,
            body_limit,
            directives,
            routes: _,
            services: _,
        } = p;
        Key {
            id: id.clone(),
            mode: mode.clone(),
            paranoia_level: *paranoia_level,
            exclude: exclude.clone(),
            remove_rules: remove_rules.clone(),
            response: *response,
            body_limit: *body_limit,
            directives: directives.clone(),
        }
    }
}

/// What a profile definition compiled to: an engine, held only by the
/// routes and flows bound to it, or why it does not compile.
enum Known {
    Compiled(Weak<Waf>),
    Failed(String),
}

enum LoadError {
    Profile(String),
    RuleFile(String),
}

/// The rule set in use, set at start-up.
static RULE_SET: RwLock<Option<Arc<RuleSet>>> = RwLock::new(None);

#[cfg(test)]
thread_local! {
    /// A test's own rule set, in place of the installed one on its thread.
    static THREAD_RULE_SET: std::cell::RefCell<Option<Arc<RuleSet>>> =
        const { std::cell::RefCell::new(None) };
}

/// Makes `rules` the rule set profiles compile.
pub fn install(rules: RuleSet) {
    *RULE_SET.write().unwrap_or_else(PoisonError::into_inner) = Some(Arc::new(rules));
}

fn rule_set() -> Option<Arc<RuleSet>> {
    #[cfg(test)]
    if let Some(rules) = THREAD_RULE_SET.with(|r| r.borrow().clone()) {
        return Some(rules);
    }
    RULE_SET
        .read()
        .unwrap_or_else(PoisonError::into_inner)
        .clone()
}

/// The profiles of a snapshot, compiled as routes and flows ask for them.
pub struct Profiles<'a> {
    rules: Option<Arc<RuleSet>>,
    all: &'a [WafProfile],
    by_id: HashMap<&'a str, &'a WafProfile>,
    taken: RefCell<HashMap<&'a str, Result<Arc<Waf>, String>>>,
}

/// The profiles of a snapshot. None is compiled until it is asked for.
pub fn compile_profiles(profiles: &[WafProfile]) -> Profiles<'_> {
    Profiles {
        rules: rule_set(),
        all: profiles,
        by_id: profiles.iter().map(|p| (p.id.as_str(), p)).collect(),
        taken: RefCell::new(HashMap::new()),
    }
}

impl Profiles<'_> {
    /// The engine of profile `id`, or why it does not compile; `None` if
    /// there is no such profile. An engine a snapshot still uses for the
    /// same rules is shared.
    pub fn get(&self, id: &str) -> Option<Result<Arc<Waf>, String>> {
        let (&id, &p) = self.by_id.get_key_value(id)?;
        let mut taken = self.taken.borrow_mut();
        let result = taken.entry(id).or_insert_with(|| match &self.rules {
            None => Err(NO_RULE_SET.to_string()),
            Some(rules) => rules.engine(p),
        });
        Some(result.clone())
    }

    /// Why each profile does not compile, by id. Those no route or flow
    /// took are checked too, compiled only if their rules are new and not
    /// kept. The rule set forgets the definitions of earlier snapshots.
    pub fn errors(&self) -> Vec<(String, String)> {
        let taken = self.taken.borrow();
        let mut errors = Vec::new();
        for (&id, &p) in &self.by_id {
            let result = match (taken.get(id), &self.rules) {
                (Some(r), _) => r.as_ref().map(drop).map_err(Clone::clone),
                (None, None) => Err(NO_RULE_SET.to_string()),
                (None, Some(rules)) => rules.check(p),
            };
            if let Err(e) = result {
                errors.push((id.to_string(), e));
            }
        }
        if let Some(rules) = &self.rules {
            rules.keep(self.all);
        }
        errors.sort();
        errors
    }
}

const NO_RULE_SET: &str = "the gateway has no WAF rule set (--waf-rules)";

/// A profile, compiled once, shared by every request bound to it.
pub struct Waf {
    profile: Arc<str>,
    engine: coraza::Waf,
    mode: Mode,
    inspect_response: bool,
    error_log: Option<Arc<Mutex<File>>>,
}

/// The most request body a profile inspects: 64 MiB.
const MAX_BODY_LIMIT: usize = 64 * 1024 * 1024;

/// The Core Rule Set groups a profile may leave out: the attack ones, not
/// those that set up, score and report.
const GROUPS: &[u16] = &[
    911, 913, 920, 921, 922, 930, 931, 932, 933, 934, 941, 942, 943, 944, 950, 951, 952, 953, 954,
    955, 956,
];

/// The rules a profile adds to the rule set: before it, the paranoia
/// level; after it, the mode, limits, removals and the profile's own
/// directives.
fn directives(p: &WafProfile) -> Result<(Mode, String, String), String> {
    let mode = match p.mode.as_deref() {
        None | Some("detect") => Mode::Detect,
        Some("block") => Mode::Block,
        Some(other) => return Err(format!("mode {other:?}: detect or block")),
    };
    let level = p.paranoia_level.unwrap_or(1);
    if !(1..=4).contains(&level) {
        return Err(format!("paranoia_level {level}: 1 to 4"));
    }
    let before = format!(
        "SecAction \"id:9990001,phase:1,pass,nolog,t:none,\
         setvar:tx.blocking_paranoia_level={level}\"\n"
    );
    let mut after = String::new();
    let engine = match mode {
        Mode::Detect => "DetectionOnly",
        Mode::Block => "On",
    };
    after.push_str(&format!("SecRuleEngine {engine}\n"));
    let response = if p.response { "On" } else { "Off" };
    after.push_str(&format!("SecResponseBodyAccess {response}\n"));
    let limit = p.body_limit.unwrap_or(1024 * 1024);
    if !(1..=MAX_BODY_LIMIT).contains(&limit) {
        return Err(format!("body_limit {limit}: 1 to {MAX_BODY_LIMIT} bytes"));
    }
    after.push_str(&format!("SecRequestBodyLimit {limit}\n"));
    for g in &p.exclude {
        if !GROUPS.contains(g) {
            return Err(format!(
                "exclude {g}: not a rule group that can be left out"
            ));
        }
        after.push_str(&format!("SecRuleRemoveById {g}000-{g}999\n"));
    }
    for r in &p.remove_rules {
        let valid = r
            .split_once('-')
            .map_or_else(|| vec![r.as_str()], |(a, b)| vec![a, b])
            .iter()
            .all(|n| !n.is_empty() && n.bytes().all(|b| b.is_ascii_digit()));
        if !valid {
            return Err(format!("remove_rules {r:?}: an id or a range of ids"));
        }
        after.push_str(&format!("SecRuleRemoveById {r}\n"));
    }
    if let Some(d) = &p.directives {
        let includes = d.lines().any(|l| {
            l.trim_start()
                .get(..7)
                .is_some_and(|w| w.eq_ignore_ascii_case("include"))
        });
        if includes {
            return Err("directives: Include is not allowed".into());
        }
        after.push_str(d);
        after.push('\n');
    }
    Ok((mode, before, after))
}

impl Waf {
    /// Compiles `profile` over the rule set. Directives the engine does not
    /// support are skipped and logged, as with Coraza's own servers.
    pub fn load(rules: &RuleSet, profile: &WafProfile) -> Result<Self, String> {
        Self::try_load(rules, profile).map_err(|e| match e {
            LoadError::Profile(e) | LoadError::RuleFile(e) => e,
        })
    }

    fn try_load(rules: &RuleSet, profile: &WafProfile) -> Result<Self, LoadError> {
        let (mode, before, after) = directives(profile).map_err(LoadError::Profile)?;
        let mut parser = Parser::new();
        *parser.config_mut() = WafConfig {
            request_body_access: true,
            web_app_id: "fuseone-gw".to_owned(),
            ..WafConfig::default()
        };
        parser.skip_failed_directives();
        if let Some(file) = &rules.error_log {
            let file = file.clone();
            parser.on_error_log(move |matched| {
                let mut f = file.lock().unwrap_or_else(PoisonError::into_inner);
                let _ = writeln!(f, "{}", matched.error_log());
            });
        }
        parser
            .from_string(&before)
            .map_err(|e| LoadError::Profile(format!("profile: {e}")))?;
        parser
            .from_file(&rules.rules)
            .map_err(|e| LoadError::RuleFile(format!("{}: {e}", rules.rules.display())))?;
        let skipped = parser.skipped().len();
        parser
            .from_string(&after)
            .map_err(|e| LoadError::Profile(format!("profile: {e}")))?;
        for (i, s) in parser.skipped().iter().enumerate() {
            if i < skipped {
                log::warn!("waf: skipped {s}");
            } else {
                return Err(LoadError::Profile(format!("profile: {s}")));
            }
        }
        let engine = parser
            .into_waf()
            .map_err(|e| LoadError::Profile(e.to_string()))?;
        Ok(Waf {
            profile: profile.id.as_str().into(),
            engine,
            mode,
            inspect_response: profile.response,
            error_log: rules.error_log.clone(),
        })
    }

    pub fn profile(&self) -> &str {
        &self.profile
    }

    pub fn mode(&self) -> Mode {
        self.mode
    }

    pub fn rule_count(&self) -> usize {
        self.engine.rule_count()
    }
}

/// The request as it reached the gateway.
pub struct Request<'a> {
    pub method: &'a str,
    /// Path and query as the client sent them.
    pub uri: &'a str,
    pub version: http::Version,
    pub headers: &'a http::HeaderMap,
    /// Headers the gateway set in place of the client's, with what the
    /// client sent: the rules see the latter.
    pub replaced: &'a [(&'static str, Option<http::HeaderValue>)],
    pub client: Option<SocketAddr>,
    pub server: Option<SocketAddr>,
}

/// A request the WAF stops.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Block {
    pub rule_id: i32,
    /// The rule's status; 403 when it sets none.
    pub status: u16,
    /// The target of a `redirect`.
    pub location: Option<String>,
}

/// One request under inspection.
pub struct Inspection {
    profile: Arc<str>,
    tx: Transaction,
    mode: Mode,
    inspect_response: bool,
    blocked: Option<Block>,
    /// The response body kept for the rules, up to their limit.
    response: Option<Vec<u8>>,
    response_limit: usize,
}

impl Waf {
    /// Inspects the request line and headers (phase 1).
    pub fn begin(&self, req: &Request<'_>) -> Inspection {
        if let Some(file) = &self.error_log {
            if let Some(marker) = req.headers.get("x-crs-test") {
                let marker = escape(&String::from_utf8_lossy(marker.as_bytes()));
                let mut f = file.lock().unwrap_or_else(PoisonError::into_inner);
                let _ = writeln!(f, "[X-CRS-Test \"{marker}\"]");
            }
        }
        let mut tx = self.engine.new_transaction();
        if let Some(a) = req.client {
            tx.set_remote_addr(a.ip().to_string());
            tx.set_remote_port(a.port());
        }
        if let Some(a) = req.server {
            tx.set_server_addr(a.ip().to_string());
            tx.set_server_port(a.port());
        }
        tx.process_uri(req.uri, req.method, protocol(req.version));
        if let Some(host) = req.headers.get("host") {
            tx.set_server_name(host.as_bytes());
        }
        for (name, value) in req.headers {
            if !req.replaced.iter().any(|(n, _)| *n == name.as_str()) {
                tx.add_request_header(name.as_str(), value.as_bytes());
            }
        }
        for (name, value) in req.replaced {
            if let Some(value) = value {
                tx.add_request_header(name, value.as_bytes());
            }
        }
        let interruption = tx.process_request_headers();
        let mut inspection = Inspection {
            profile: self.profile.clone(),
            tx,
            mode: self.mode,
            inspect_response: self.inspect_response,
            blocked: None,
            response: None,
            response_limit: 0,
        };
        inspection.note(interruption);
        inspection
    }
}

impl Inspection {
    /// The profile inspecting the request.
    pub fn profile(&self) -> &str {
        &self.profile
    }

    /// How much of the body the rules read, if they read it and nothing
    /// stopped the request yet.
    pub fn body_limit(&self) -> Option<usize> {
        if self.blocked.is_some() {
            return None;
        }
        usize::try_from(self.tx.request_body_limit())
            .ok()
            .filter(|l| *l > 0)
    }

    /// Inspects the body (phase 2): what was read of it, the whole of it or
    /// its first bytes.
    pub fn body(&mut self, data: &[u8]) {
        if self.blocked.is_some() {
            return;
        }
        let interruption = self.tx.process_request_body(data);
        self.note(interruption);
    }

    /// Inspects the response headers (phase 3); true when the rules read
    /// the body, which is then given with [`Self::response_chunk`].
    pub fn response_headers(
        &mut self,
        status: u16,
        version: http::Version,
        headers: &http::HeaderMap,
    ) -> bool {
        if !self.inspect_response || self.blocked.is_some() {
            return false;
        }
        for (name, value) in headers {
            self.tx.add_response_header(name.as_str(), value.as_bytes());
        }
        // logged only (see the module's notes)
        let _ = self.tx.process_response_headers(status, protocol(version));
        let reads = self.tx.response_body_access() && self.tx.is_response_body_processable();
        if reads {
            self.response_limit = usize::try_from(self.tx.response_body_limit()).unwrap_or(0);
            self.response = Some(Vec::new());
        }
        reads
    }

    /// A part of the response body, kept up to the rules' limit.
    pub fn response_chunk(&mut self, chunk: &[u8]) {
        if let Some(kept) = self.response.as_mut() {
            // one byte over tells the engine the body was cut
            let room = (self.response_limit + 1).saturating_sub(kept.len());
            kept.extend_from_slice(&chunk[..chunk.len().min(room)]);
        }
    }

    /// Inspects the response body kept (phase 4).
    pub fn response_end(&mut self) {
        if let Some(kept) = self.response.take() {
            let _ = self.tx.process_response_body(&kept);
        }
    }

    /// The answer the gateway sends instead of proxying, in block mode.
    pub fn blocked(&self) -> Option<&Block> {
        self.blocked.as_ref()
    }

    /// The logged rules the request matched, in the order they ran.
    pub fn matched(&self) -> Vec<i32> {
        self.tx
            .matched_rules()
            .iter()
            .filter(|m| m.rule.log())
            .map(|m| m.rule_id())
            .collect()
    }

    /// The logged rules the request matched, with their messages, as the
    /// log store keeps them: `[{"id": 942100, "msg": "..."}]`; `None` when
    /// none matched.
    pub fn matches_json(&self) -> Option<String> {
        #[derive(serde::Serialize)]
        struct Match<'a> {
            id: i32,
            msg: &'a str,
        }
        let rules = self.tx.matched_rules();
        let matches: Vec<Match<'_>> = rules
            .iter()
            .filter(|m| m.rule.log())
            .map(|m| Match {
                id: m.rule_id(),
                msg: m.message(),
            })
            .collect();
        (!matches.is_empty()).then(|| serde_json::to_string(&matches).unwrap_or_default())
    }

    /// Runs phase 5 before the gateway reads the final list of matches.
    pub fn finish(mut self) -> Self {
        if let Err(e) = self.tx.process_logging() {
            log::warn!("waf: audit log: {e}");
        }
        self
    }

    fn note(&mut self, interruption: Option<coraza::transaction::Interruption>) {
        let Some(i) = interruption else {
            return;
        };
        if self.mode == Mode::Detect {
            return;
        }
        let location = (300..400)
            .contains(&i.status)
            .then_some(i.data)
            .filter(|d| !d.is_empty());
        self.blocked = Some(Block {
            rule_id: i.rule_id,
            status: if i.status == 0 { 403 } else { i.status },
            location,
        });
    }
}

fn protocol(v: http::Version) -> &'static str {
    match v {
        http::Version::HTTP_09 => "HTTP/0.9",
        http::Version::HTTP_10 => "HTTP/1.0",
        http::Version::HTTP_2 => "HTTP/2.0",
        http::Version::HTTP_3 => "HTTP/3.0",
        _ => "HTTP/1.1",
    }
}

fn open_log(path: &Path) -> Result<File, String> {
    OpenOptions::new()
        .create(true)
        .append(true)
        .open(path)
        .map_err(|e| format!("{}: {e}", path.display()))
}

/// The marker on one line, quoted as go-ftw unquotes it.
fn escape(value: &str) -> String {
    let mut out = String::with_capacity(value.len());
    for c in value.chars() {
        match c {
            '\\' => out.push_str("\\\\"),
            '"' => out.push_str("\\\""),
            '\r' => out.push_str("\\r"),
            '\n' => out.push_str("\\n"),
            c if c.is_control() => out.push_str(&format!("\\u{{{:x}}}", c as u32)),
            c => out.push(c),
        }
    }
    out
}

/// A rule set of the tests' rules that only this thread's snapshots
/// compile with, to count what they compile.
#[cfg(test)]
pub(crate) fn test_rules_on_this_thread() -> (Arc<RuleSet>, tempfile::TempDir) {
    let dir = tempfile::tempdir().unwrap();
    let rules = dir.path().join("rules.conf");
    std::fs::write(&rules, tests::RULES).unwrap();
    let set = Arc::new(
        RuleSet::new(&Options {
            rules,
            error_log: None,
        })
        .unwrap(),
    );
    THREAD_RULE_SET.with(|r| *r.borrow_mut() = Some(set.clone()));
    (set, dir)
}

/// A rule set for the tests of other modules, installed once.
#[cfg(test)]
pub(crate) fn install_test_rules() {
    static DIR: std::sync::OnceLock<tempfile::TempDir> = std::sync::OnceLock::new();
    DIR.get_or_init(|| {
        let dir = tempfile::tempdir().unwrap();
        let rules = dir.path().join("rules.conf");
        std::fs::write(&rules, tests::RULES).unwrap();
        install(
            RuleSet::new(&Options {
                rules,
                error_log: None,
            })
            .unwrap(),
        );
        dir
    });
}

#[cfg(test)]
mod tests {
    use super::*;

    pub(super) const RULES: &str = r#"
SecRequestBodyAccess On
SecRule ARGS:q "@contains attack" "id:1001,phase:1,deny,status:403,log,msg:'attack in q'"
SecRule REQUEST_HEADERS:User-Agent "@contains scanner" "id:1002,phase:1,deny,status:418,log"
SecRule REQUEST_BODY "@contains evil" "id:1003,phase:2,deny,status:403,log"
SecRule ARGS:go "@streq away" "id:1004,phase:1,redirect:https://example.com/,log"
SecRule ARGS:q "@contains quiet" "id:1005,phase:1,pass,nolog"
SecResponseBodyAccess On
SecResponseBodyMimeType text/plain
SecRule RESPONSE_STATUS "@streq 500" "id:1006,phase:3,pass,log"
SecRule RESPONSE_BODY "@contains secret" "id:1007,phase:4,deny,log"
SecRule TX:BLOCKING_PARANOIA_LEVEL "@ge 2" "id:1008,phase:1,pass,log"
SecRule REQUEST_HEADERS:X-Forwarded-Host "@contains evil" "id:1009,phase:1,deny,log"
SecRule ARGS:lang "@streq php" "id:933110,phase:1,deny,log"
"#;

    fn rule_set(error_log: Option<PathBuf>) -> (RuleSet, tempfile::TempDir) {
        let dir = tempfile::tempdir().unwrap();
        let rules = dir.path().join("rules.conf");
        std::fs::write(&rules, RULES).unwrap();
        (RuleSet::new(&Options { rules, error_log }).unwrap(), dir)
    }

    fn profile(conf: serde_json::Value) -> WafProfile {
        serde_json::from_value(conf).unwrap()
    }

    fn load(conf: serde_json::Value) -> Waf {
        let (rules, _dir) = rule_set(None);
        Waf::load(&rules, &profile(conf)).unwrap()
    }

    fn block() -> Waf {
        load(serde_json::json!({"id": "p", "mode": "block"}))
    }

    fn headers(pairs: &[(&'static str, &str)]) -> http::HeaderMap {
        let mut h = http::HeaderMap::new();
        h.insert("host", "api.example.com".parse().unwrap());
        for (k, v) in pairs {
            h.insert(*k, v.parse().unwrap());
        }
        h
    }

    fn get<'a>(uri: &'a str, headers: &'a http::HeaderMap) -> Request<'a> {
        Request {
            method: "GET",
            uri,
            version: http::Version::HTTP_11,
            headers,
            replaced: &[],
            client: Some("10.0.0.1:5000".parse().unwrap()),
            server: Some("10.0.0.2:80".parse().unwrap()),
        }
    }

    fn matched(waf: &Waf, uri: &str) -> Vec<i32> {
        let h = headers(&[]);
        waf.begin(&get(uri, &h)).matched()
    }

    #[test]
    fn a_profile_compiles_the_rule_set_and_its_own_directives() {
        let waf = load(serde_json::json!({"id": "p"}));
        assert_eq!(waf.profile(), "p");
        assert_eq!(waf.mode(), Mode::Detect, "detect by default");
        // the rule set's 10, and the profile's paranoia level
        assert_eq!(waf.rule_count(), 11);
        let (rules, _dir) = rule_set(None);
        let missing = RuleSet::new(&Options {
            rules: "/nonexistent/rules.conf".into(),
            error_log: None,
        })
        .unwrap();
        assert!(Waf::load(&missing, &profile(serde_json::json!({"id": "p"}))).is_err());
        for bad in [
            serde_json::json!({"id": "p", "mode": "drop"}),
            serde_json::json!({"id": "p", "paranoia_level": 5}),
            serde_json::json!({"id": "p", "exclude": [949]}),
            serde_json::json!({"id": "p", "remove_rules": ["1001; SecRuleEngine Off"]}),
            serde_json::json!({"id": "p", "directives": "  include /etc/passwd"}),
            serde_json::json!({"id": "p", "directives": "SecRule ARGS \"@bogus\" \"id:1\""}),
        ] {
            assert!(Waf::load(&rules, &profile(bad.clone())).is_err(), "{bad}");
        }
    }

    #[test]
    fn the_profile_sets_the_paranoia_level() {
        assert_eq!(matched(&block(), "/"), Vec::<i32>::new());
        let waf = load(serde_json::json!({"id": "p", "paranoia_level": 2}));
        assert_eq!(matched(&waf, "/"), vec![1008]);
    }

    #[test]
    fn the_profile_leaves_groups_and_rules_out_and_adds_its_own() {
        assert_eq!(matched(&block(), "/?lang=php&q=attack"), vec![1001]);
        let waf = load(serde_json::json!({
            "id": "p", "mode": "detect", "exclude": [933], "remove_rules": ["1000-1001"],
            "directives": "SecRule ARGS:x \"@streq y\" \"id:2001,phase:1,pass,log\""
        }));
        assert_eq!(matched(&waf, "/?lang=php&q=attack&x=y"), vec![2001]);
    }

    #[test]
    fn detect_records_the_rules_and_lets_the_request_through() {
        let waf = load(serde_json::json!({"id": "p"}));
        let h = headers(&[("user-agent", "scanner/1.0")]);
        let i = waf.begin(&get("/search?q=an+attack", &h));
        assert_eq!(i.blocked(), None);
        assert_eq!(i.matched(), vec![1001, 1002]);
        assert_eq!(
            i.matches_json().as_deref(),
            Some(r#"[{"id":1001,"msg":"attack in q"},{"id":1002,"msg":""}]"#)
        );
        assert_eq!(i.profile(), "p");
        i.finish();
    }

    #[test]
    fn block_answers_with_the_rules_status() {
        let waf = block();
        let h = headers(&[("user-agent", "scanner/1.0")]);
        let i = waf.begin(&get("/search", &h));
        assert_eq!(
            i.blocked().map(|b| (b.rule_id, b.status)),
            Some((1002, 418))
        );
        assert_eq!(i.body_limit(), None, "a stopped request's body is not read");

        let h = headers(&[]);
        let i = waf.begin(&get("/x?go=away", &h));
        let b = i.blocked().unwrap();
        assert_eq!(b.status, 302);
        assert_eq!(b.location.as_deref(), Some("https://example.com/"));
    }

    #[test]
    fn a_clean_request_matches_nothing() {
        let h = headers(&[]);
        let mut i = block().begin(&get("/search?q=quiet+please", &h));
        assert_eq!(i.body_limit(), Some(1024 * 1024), "the profile's limit");
        i.body(b"hello");
        assert_eq!(i.blocked(), None);
        assert!(i.matched().is_empty(), "nolog rules are left out");
        assert_eq!(i.matches_json(), None);
    }

    #[test]
    fn the_rules_see_the_headers_the_client_sent() {
        let h = headers(&[("x-forwarded-host", "api.example.com")]);
        let replaced = [("x-forwarded-host", Some("evil.example".parse().unwrap()))];
        let req = Request {
            replaced: &replaced,
            ..get("/", &h)
        };
        assert_eq!(block().begin(&req).blocked().map(|b| b.rule_id), Some(1009));
    }

    #[test]
    fn the_body_is_inspected() {
        // as in ModSecurity, REQUEST_BODY needs a body processor: a form
        let h = headers(&[("content-type", "application/x-www-form-urlencoded")]);
        let req = Request {
            method: "POST",
            ..get("/upload", &h)
        };
        let mut i = block().begin(&req);
        assert_eq!(i.blocked(), None);
        i.body(b"note=some+evil+payload");
        assert_eq!(i.blocked().map(|b| b.rule_id), Some(1003));
    }

    #[test]
    fn without_response_inspection_no_response_rule_runs() {
        for enabled in [true, false] {
            let waf = load(serde_json::json!({"id":"p", "response": enabled}));
            let h = headers(&[]);
            let mut inspection = waf.begin(&get("/", &h));
            inspection.body(b"");
            assert!(inspection.matched().is_empty());
            inspection.response_headers(500, http::Version::HTTP_11, &http::HeaderMap::new());
            inspection.response_end();
            let expected = if enabled { vec![1006] } else { vec![] };
            assert_eq!(inspection.matched(), expected, "response = {enabled}");
        }
    }

    #[test]
    fn the_response_is_inspected_when_the_profile_says_so_and_only_logged() {
        let waf = load(serde_json::json!({"id": "p", "mode": "block", "response": true}));
        let h = headers(&[]);
        let mut i = waf.begin(&get("/", &h));
        i.body(b"");
        let mut rh = http::HeaderMap::new();
        rh.insert("content-type", "text/plain".parse().unwrap());
        assert!(i.response_headers(500, http::Version::HTTP_11, &rh));
        i.response_chunk(b"the sec");
        i.response_chunk(b"ret is out");
        i.response_end();
        assert_eq!(i.matched(), vec![1006, 1007]);
        assert_eq!(i.blocked(), None, "the answer is already on its way");

        // a body of a type the rules do not read is not kept
        let mut i = waf.begin(&get("/", &h));
        i.body(b"");
        rh.insert("content-type", "image/png".parse().unwrap());
        assert!(!i.response_headers(200, http::Version::HTTP_11, &rh));

        // nor any body, by default
        let mut i = block().begin(&get("/", &h));
        i.body(b"");
        rh.insert("content-type", "text/plain".parse().unwrap());
        assert!(!i.response_headers(200, http::Version::HTTP_11, &rh));
    }

    #[test]
    fn unchanged_profiles_are_not_compiled_again() {
        let (rules, _dir) = test_rules_on_this_thread();
        let p = profile(serde_json::json!({"id": "cached", "paranoia_level": 3}));
        let one = |p: &WafProfile| {
            compile_profiles(std::slice::from_ref(p))
                .get(&p.id)
                .unwrap()
        };
        let first = one(&p).unwrap();
        assert!(Arc::ptr_eq(&first, &one(&p).unwrap()));
        let rebound = WafProfile {
            routes: vec!["r".into()],
            name: Some("renamed".into()),
            desc: Some("described".into()),
            ..p.clone()
        };
        assert!(
            Arc::ptr_eq(&first, &one(&rebound).unwrap()),
            "binding other routes does not compile it again"
        );
        assert_eq!(rules.compiles(), 1);
        let changed = WafProfile {
            mode: Some("block".into()),
            ..p.clone()
        };
        assert!(!Arc::ptr_eq(&first, &one(&changed).unwrap()));
        assert_eq!(rules.compiles(), 2);
        let renamed = WafProfile {
            id: "other".into(),
            ..p
        };
        assert_eq!(
            one(&renamed).unwrap().profile(),
            "other",
            "an id is its own"
        );
        let bad = profile(serde_json::json!({"id": "bad", "mode": "x"}));
        assert!(compile_profiles(&[bad]).get("bad").unwrap().is_err());
        assert!(compile_profiles(&[]).get("cached").is_none());
    }

    #[test]
    fn profiles_nothing_takes_are_checked_once_and_not_kept() {
        let (rules, _dir) = test_rules_on_this_thread();
        let defs = [
            profile(serde_json::json!({"id": "idle", "paranoia_level": 2})),
            profile(serde_json::json!({"id": "broken", "directives": "SecNoSuchDirective on"})),
        ];
        for _ in 0..10 {
            let errors = compile_profiles(&defs).errors();
            assert_eq!(errors.len(), 1, "{errors:?}");
            assert_eq!(errors[0].0, "broken");
        }
        assert_eq!(rules.compiles(), 2, "each is compiled once");
        assert_eq!(rules.known(), 2);
        // taken afterwards, the idle one has no engine yet
        let p = compile_profiles(&defs);
        let idle = p.get("idle").unwrap().unwrap();
        assert_eq!(p.errors().len(), 1);
        assert_eq!(rules.compiles(), 3);
        // gone from the snapshot, forgotten
        compile_profiles(&defs[..1]).errors();
        assert_eq!(rules.known(), 1);
        let held = Arc::downgrade(&idle);
        drop((p, idle));
        assert!(
            held.upgrade().is_none(),
            "no engine is held past its routes"
        );
        // without a rule set, every profile says so
        let none = Profiles {
            rules: None,
            ..compile_profiles(&defs)
        };
        assert_eq!(none.errors().len(), 2);
        assert_eq!(
            none.get("idle").unwrap().err().as_deref(),
            Some(NO_RULE_SET)
        );
    }

    #[test]
    fn the_error_log_has_each_requests_marker_then_its_matches() {
        let dir = tempfile::tempdir().unwrap();
        let log = dir.path().join("error.log");
        let (rules, _rules) = rule_set(Some(log.clone()));
        let waf = Waf::load(&rules, &profile(serde_json::json!({"id": "p"}))).unwrap();
        let h = headers(&[("x-crs-test", "test-1 \"quoted\"")]);
        waf.begin(&get("/search?q=attack", &h)).finish();
        let text = std::fs::read_to_string(&log).unwrap();
        let mut lines = text.lines();
        assert_eq!(lines.next(), Some(r#"[X-CRS-Test "test-1 \"quoted\""]"#));
        let line = lines.next().unwrap();
        assert!(line.contains(r#"[id "1001"]"#), "{line}");
        assert!(line.contains("attack in q"), "{line}");
    }

    /// Two reloads without the rule file, then ten with it: only what it
    /// failed is compiled again, and a profile's own error stays.
    #[test]
    fn reloads_without_the_rule_file_compile_again_only_what_it_failed() {
        let (rules, tmp) = test_rules_on_this_thread();
        let saved = tmp.path().join("saved");
        let profile = |id: &str| WafProfile {
            id: id.to_string(),
            ..Default::default()
        };
        let broken = WafProfile {
            paranoia_level: Some(9),
            ..profile("broken")
        };
        let first = [profile("live"), profile("idle"), broken.clone()];
        let live = {
            let p = compile_profiles(&first);
            let live = p.get("live").unwrap().unwrap();
            assert_eq!(p.errors().len(), 1);
            live
        };
        assert_eq!((rules.compiles(), rules.known()), (3, 3));
        let defs = [profile("live"), profile("idle"), broken, profile("new")];
        std::fs::rename(&rules.rules, &saved).unwrap();
        for i in 1..=2 {
            let p = compile_profiles(&defs);
            assert!(Arc::ptr_eq(&live, &p.get("live").unwrap().unwrap()));
            // taken now, the idle one was checked before but has no engine
            for _ in 0..10 {
                assert!(p.get("idle").unwrap().is_err());
            }
            let errors = p.errors();
            assert_eq!(
                errors.iter().map(|e| e.0.as_str()).collect::<Vec<_>>(),
                ["broken", "idle", "new"]
            );
            assert!(errors[0].1.contains("paranoia_level"));
            assert_eq!((rules.compiles(), rules.known()), (3 + 2 * i, 2));
        }
        std::fs::rename(&saved, &rules.rules).unwrap();
        let active = {
            let p = compile_profiles(&defs);
            let idle = p.get("idle").unwrap().unwrap();
            let errors = p.errors();
            assert_eq!(errors.len(), 1);
            assert_eq!(errors[0].0, "broken");
            assert_eq!((rules.compiles(), rules.known()), (9, 4));
            idle
        };
        for _ in 0..10 {
            let p = compile_profiles(&defs);
            assert!(Arc::ptr_eq(&live, &p.get("live").unwrap().unwrap()));
            assert!(Arc::ptr_eq(&active, &p.get("idle").unwrap().unwrap()));
            assert_eq!(p.errors().len(), 1);
        }
        assert_eq!((rules.compiles(), rules.known()), (9, 4));
    }
}
