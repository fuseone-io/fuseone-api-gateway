// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `script` (FuseOne's own): JavaScript an operator writes for what the
//! other plugins do not cover, run by an embedded QuickJS-ng engine.
//!
//! The source defines a function per phase it runs in, each given `r`, a
//! view of the request:
//!
//! - `request(r)`: before proxying; may change the request sent upstream
//!   or answer in its place (`r.respond`);
//! - `response(r)`: once the upstream (or a plugin) answered, before the
//!   answer goes out; may change its status and headers, or replace it;
//! - `body(r, text)`: with the answer's body (decoded, at most
//!   `max_body_size` bytes); returns the body to send, or nothing to keep
//!   it;
//! - `log(r)`: after the answer was sent.
//!
//! `r` reads any gateway variable (`r.var("remote_addr")`, `ctx_<name>`
//! set by http-callout or `r.setVar`) and the request's parts; what it
//! changes is applied once the function returns. There is no I/O: no
//! network, files, timers or modules. Each call is bounded in time
//! (`timeout_ms`), the engine in memory (`memory_limit_mb`) and stack; an
//! engine that ran out of either is dropped and made anew.
//!
//! An engine is made per worker thread and per configured script, on its
//! first request, and kept for the next ones: top-level state lives on in
//! it, but is neither shared between threads nor kept across reloads.

use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
    ResponseHeader,
};
use rquickjs::{Context, Ctx, Function, Persistent, Runtime};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::cell::{Cell, RefCell};
use std::collections::HashMap;
use std::rc::Rc;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Weak};
use std::time::{Duration, Instant};

const NAME: &str = "script";

/// How long the top-level code may run when an engine loads.
const LOAD_TIMEOUT: Duration = Duration::from_secs(1);

const STACK_SIZE: usize = 512 * 1024;

/// The API scripts see, defined once the script loaded: the phase
/// functions it declared are taken from the global scope.
const GLUE: &str = r#""use strict";
(() => {
  const v = globalThis.__gw_var, l = globalThis.__gw_log;
  const hname = (n) => String(n).toLowerCase().replace(/-/g, "_");
  const handlers = {};
  for (const n of ["request", "response", "body", "log"]) {
    if (typeof globalThis[n] === "function") handlers[n] = globalThis[n];
  }
  class R {
    constructor(phase) { this.phase = phase; this.actions = []; }
    var(n) { return v(String(n)); }
    get method() { return v("request_method"); }
    get path() { return v("uri"); }
    get query() { return v("args"); }
    get host() { return v("host"); }
    get clientIp() { return v("remote_addr"); }
    get routeId() { return v("route_id"); }
    get serviceId() { return v("service_id"); }
    get consumer() { return v("consumer_name"); }
    get status() { const s = v("status"); return s === undefined ? undefined : Number(s); }
    get body() { return v("request_body"); }
    arg(n) { return v("arg_" + String(n)); }
    cookie(n) { return v("cookie_" + String(n)); }
    header(n) { return v("http_" + hname(n)); }
    responseHeader(n) { return v("sent_http_" + hname(n)); }
    setHeader(n, val) { this.actions.push(["set_header", String(n), String(val)]); }
    removeHeader(n) { this.actions.push(["remove_header", String(n)]); }
    setVar(n, val) { this.actions.push(["var", String(n), String(val)]); }
    setPath(p) { this.actions.push(["path", String(p)]); }
    setStatus(s) { this.actions.push(["status", Number(s)]); }
    respond(status, body, headers) {
      let text = "";
      const hs = [];
      if (typeof body === "string") text = body;
      else if (body !== undefined && body !== null) {
        text = JSON.stringify(body);
        hs.push(["content-type", "application/json"]);
      }
      for (const [k, val] of Object.entries(headers ?? {})) hs.push([String(k), String(val)]);
      this.actions.push(["respond", Number(status), text, hs]);
    }
    log(...args) { l(args.map(String).join(" ")); }
  }
  globalThis.__gw_call = (phase, body) => {
    const r = new R(phase);
    const out = handlers[phase](r, body);
    const text = phase === "body" && out !== undefined && out !== null ? String(out) : null;
    return JSON.stringify([r.actions, text]);
  };
  return Object.keys(handlers).join(",");
})()"#;

fn ten() -> i64 {
    10
}
fn sixteen() -> i64 {
    16
}
fn one_mib() -> i64 {
    1 << 20
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    source: String,
    #[serde(default = "ten")]
    #[schemars(range(min = 1, max = 1000))]
    timeout_ms: i64,
    #[serde(default = "sixteen")]
    #[schemars(range(min = 1, max = 256))]
    memory_limit_mb: i64,
    #[serde(default = "one_mib")]
    #[schemars(range(min = 1, max = 10485760))]
    max_body_size: i64,
    #[serde(default)]
    read_request_body: bool,
    #[schemars(extend("enum" = ["fail", "continue"], "default" = "fail"))]
    on_error: Option<String>,
}

/// The phase functions a script declares.
#[derive(Debug, Clone, Copy, Default)]
struct Phases {
    request: bool,
    response: bool,
    body: bool,
    log: bool,
}

pub struct Script {
    /// The engines of this script are found by it.
    id: u64,
    /// Dropped with the plugin: engines whose script is gone are pruned.
    alive: Arc<()>,
    source: Arc<str>,
    timeout: Duration,
    memory: usize,
    max_body: usize,
    read_body: bool,
    /// Errors answer 500 (else the request goes on as if no script ran).
    fail: bool,
    phases: Phases,
}

static IDS: AtomicU64 = AtomicU64::new(1);

fn ranged(name: &str, v: i64, min: i64, max: i64) -> Result<i64, BuildError> {
    if v < min || v > max {
        return Err(invalid(
            NAME,
            format!("{name} must be between {min} and {max}"),
        ));
    }
    Ok(v)
}

impl Script {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let timeout = Duration::from_millis(ranged("timeout_ms", c.timeout_ms, 1, 1000)? as u64);
        let memory = ranged("memory_limit_mb", c.memory_limit_mb, 1, 256)? as usize * 1024 * 1024;
        let max_body = ranged("max_body_size", c.max_body_size, 1, 10 << 20)? as usize;
        let fail = match c.on_error.as_deref().unwrap_or("fail") {
            "fail" => true,
            "continue" => false,
            other => {
                return Err(invalid(
                    NAME,
                    format!("on_error {other:?}: fail or continue"),
                ))
            }
        };
        let source: Arc<str> = c.source.into();
        // loaded once here, for its errors and its phase functions
        let (_, declared) = Engine::new(&source, memory).map_err(|e| invalid(NAME, e))?;
        let mut phases = Phases::default();
        for p in declared.split(',') {
            match p {
                "request" => phases.request = true,
                "response" => phases.response = true,
                "body" => phases.body = true,
                "log" => phases.log = true,
                _ => {}
            }
        }
        if declared.is_empty() {
            return Err(invalid(
                NAME,
                "the source declares none of request, response, body and log",
            ));
        }
        Ok(Script {
            id: IDS.fetch_add(1, Ordering::Relaxed),
            alive: Arc::new(()),
            source,
            timeout,
            memory,
            max_body,
            read_body: c.read_request_body,
            fail,
            phases,
        })
    }
}

/// Why a call did not complete.
struct Failure {
    outcome: &'static str,
    message: String,
}

/// One engine: a runtime with its limits, the script loaded in it.
struct Engine {
    // dropped first: the runtime must outlive what it holds
    call: Persistent<Function<'static>>,
    context: Context,
    _runtime: Runtime,
    deadline: Rc<Cell<Option<Instant>>>,
    fired: Rc<Cell<bool>>,
}

/// The text of a caught exception.
fn caught(ctx: &Ctx, e: rquickjs::Error) -> String {
    if !matches!(e, rquickjs::Error::Exception) {
        return e.to_string();
    }
    let v = ctx.catch();
    if let Some(ex) = v.as_exception() {
        let msg = ex.message().unwrap_or_default();
        return match ex.stack() {
            Some(stack) if !stack.is_empty() => format!("{msg}\n{stack}"),
            _ => msg,
        };
    }
    v.as_string()
        .and_then(|s| s.to_string().ok())
        .unwrap_or_else(|| format!("{v:?}"))
}

impl Engine {
    /// An engine with `source` loaded, and the phase functions it declares.
    fn new(source: &str, memory: usize) -> Result<(Engine, String), String> {
        let runtime = Runtime::new().map_err(|e| e.to_string())?;
        runtime.set_memory_limit(memory);
        runtime.set_max_stack_size(STACK_SIZE);
        let deadline: Rc<Cell<Option<Instant>>> = Rc::default();
        let fired: Rc<Cell<bool>> = Rc::default();
        {
            let (deadline, fired) = (deadline.clone(), fired.clone());
            runtime.set_interrupt_handler(Some(Box::new(move || {
                let over = deadline.get().is_some_and(|d| Instant::now() >= d);
                if over {
                    fired.set(true);
                }
                over
            })));
        }
        let context = Context::full(&runtime).map_err(|e| e.to_string())?;
        deadline.set(Some(Instant::now() + LOAD_TIMEOUT));
        let loaded = context.with(|ctx| -> Result<_, String> {
            let globals = ctx.globals();
            let fail = |e: rquickjs::Error| caught(&ctx, e);
            globals
                .set(
                    "__gw_var",
                    Function::new(ctx.clone(), |name: String| lookup(&name)).map_err(fail)?,
                )
                .map_err(fail)?;
            globals
                .set(
                    "__gw_log",
                    Function::new(ctx.clone(), |msg: String| script_log(&msg)).map_err(fail)?,
                )
                .map_err(fail)?;
            // strict, on the first line: line numbers stay the source's
            ctx.eval::<(), _>(format!("\"use strict\";{source}"))
                .map_err(fail)?;
            let declared: String = ctx.eval(GLUE).map_err(fail)?;
            let call: Function = globals.get("__gw_call").map_err(fail)?;
            Ok((Persistent::save(&ctx, call), declared))
        });
        deadline.set(None);
        let (call, declared) = loaded.map_err(|e| {
            if fired.get() {
                format!("the script did not load within {LOAD_TIMEOUT:?}")
            } else {
                e
            }
        })?;
        Ok((
            Engine {
                call,
                context,
                _runtime: runtime,
                deadline,
                fired,
            },
            declared,
        ))
    }
}

type Lookup<'a> = dyn Fn(&str) -> Option<String> + 'a;

thread_local! {
    /// The variables of the call running on this thread.
    static LOOKUP: Cell<Option<*const Lookup<'static>>> = const { Cell::new(None) };
    /// This thread's engines, by script.
    static ENGINES: RefCell<HashMap<u64, (Weak<()>, Engine)>> = RefCell::default();
}

/// Runs `body` with `f` as the variables scripts read.
fn with_lookup<R>(f: &Lookup<'_>, body: impl FnOnce() -> R) -> R {
    struct Reset(Option<*const Lookup<'static>>);
    impl Drop for Reset {
        fn drop(&mut self) {
            LOOKUP.with(|c| c.set(self.0));
        }
    }
    // SAFETY: only the lifetime is changed; the pointer is read by
    // `lookup` while `body` runs, and the previous one is put back (by
    // `Reset`, even on a panic) before `f` can go away.
    let p: *const Lookup<'static> = unsafe { std::mem::transmute(f as *const Lookup<'_>) };
    let _reset = Reset(LOOKUP.with(|c| c.replace(Some(p))));
    body()
}

/// How many engines this thread holds.
#[cfg(test)]
fn engines_on_this_thread() -> usize {
    ENGINES.with(|e| e.borrow().len())
}

fn lookup(name: &str) -> Option<String> {
    let p = LOOKUP.with(|c| c.get())?;
    // SAFETY: set by `with_lookup` for the length of the call
    unsafe { (*p)(name) }
}

fn script_log(msg: &str) {
    let route = lookup("route_id").unwrap_or_default();
    log::info!(target: "fuseone_gw::script", "route {route:?}: {msg}");
}

/// What a script asked for, applied once it returned.
#[derive(Debug, PartialEq)]
enum Action {
    SetHeader(String, String),
    RemoveHeader(String),
    Var(String, String),
    Path(String),
    Status(u16),
    Respond(Reply),
}

fn actions(list: &[Value]) -> Vec<Action> {
    let text = |v: &Value| v.as_str().unwrap_or_default().to_string();
    list.iter()
        .filter_map(|a| {
            let a = a.as_array()?;
            let status = |v: &Value| {
                v.as_f64()
                    .map(|s| s as u16)
                    .filter(|s| (100..=599).contains(s))
            };
            Some(match a.first()?.as_str()? {
                "set_header" => Action::SetHeader(text(a.get(1)?), text(a.get(2)?)),
                "remove_header" => Action::RemoveHeader(text(a.get(1)?)),
                "var" => Action::Var(text(a.get(1)?), text(a.get(2)?)),
                "path" => Action::Path(text(a.get(1)?)),
                "status" => Action::Status(status(a.get(1)?)?),
                "respond" => Action::Respond(Reply {
                    status: status(a.get(1)?)?,
                    body: text(a.get(2)?),
                    headers: a
                        .get(3)?
                        .as_array()?
                        .iter()
                        .filter_map(|h| {
                            let h = h.as_array()?;
                            Some((text(h.first()?), text(h.get(1)?)))
                        })
                        .collect(),
                }),
                _ => return None,
            })
        })
        .collect()
}

fn set_var(ctx: &mut PluginCtx, name: String, value: String) {
    ctx.vars.retain(|(k, _)| *k != name);
    ctx.vars.push((name, value));
}

/// What the body phase needs of the request and its answer, kept from the
/// header phase.
pub struct Pending {
    /// The answer replacing the upstream's, when the script replaced it.
    reply: Option<String>,
    /// The content encoding removed, to decode the body with.
    encoding: Option<String>,
    method: String,
    path: String,
    query: Option<String>,
    host: String,
    headers: http::HeaderMap,
    client_ip: String,
    https: bool,
    route_id: String,
    service_id: Option<String>,
    resp: ResponseHeader,
}

impl Pending {
    fn of(
        req: &RequestInfo,
        resp: &ResponseHeader,
        reply: Option<String>,
        encoding: Option<String>,
    ) -> Self {
        Pending {
            reply,
            encoding,
            method: req.method.to_string(),
            path: req.path.to_string(),
            query: req.query.map(str::to_string),
            host: req.host.to_string(),
            headers: req.headers.clone(),
            client_ip: req.client_ip.to_string(),
            https: req.https,
            route_id: req.route_id.to_string(),
            service_id: req.service_id.map(str::to_string),
            resp: resp.clone(),
        }
    }

    fn info(&self) -> RequestInfo<'_> {
        RequestInfo {
            method: &self.method,
            path: &self.path,
            query: self.query.as_deref(),
            host: &self.host,
            headers: &self.headers,
            client_ip: &self.client_ip,
            https: self.https,
            http10: false,
            route_id: &self.route_id,
            service_id: self.service_id.as_deref(),
        }
    }
}

/// Headers an answer that is replaced or rewritten no longer has right.
const BODY_HEADERS: [&str; 5] = [
    "content-length",
    "content-encoding",
    "content-range",
    "etag",
    "last-modified",
];

impl Script {
    /// Calls the script's `phase` function on this thread's engine.
    fn invoke(
        &self,
        phase: &'static str,
        body: Option<&str>,
        route: &str,
        vars: &Lookup<'_>,
    ) -> Result<(Vec<Action>, Option<String>), Failure> {
        let started = Instant::now();
        let result = self.run_engine(phase, body, vars);
        let outcome = match &result {
            Ok((a, _)) if a.iter().any(|a| matches!(a, Action::Respond(_))) => "responded",
            Ok(_) => "ok",
            Err(f) => f.outcome,
        };
        let m = crate::metrics::metrics();
        m.scripts.with_label_values(&[route, phase, outcome]).inc();
        m.script_seconds
            .with_label_values(&[route, phase])
            .observe(started.elapsed().as_secs_f64());
        if let Err(f) = &result {
            log::warn!(
                target: "fuseone_gw::script",
                "route {route:?}: {phase}: {} ({})",
                f.message,
                f.outcome
            );
        }
        result
    }

    fn run_engine(
        &self,
        phase: &'static str,
        body: Option<&str>,
        vars: &Lookup<'_>,
    ) -> Result<(Vec<Action>, Option<String>), Failure> {
        ENGINES.with(|cell| {
            let mut engines = cell.borrow_mut();
            if !engines.contains_key(&self.id) {
                // the engines of scripts no longer configured go
                engines.retain(|_, (alive, _)| alive.strong_count() > 0);
                let (engine, _) =
                    Engine::new(&self.source, self.memory).map_err(|message| Failure {
                        outcome: "error",
                        message,
                    })?;
                engines.insert(self.id, (Arc::downgrade(&self.alive), engine));
            }
            let engine = &engines[&self.id].1;
            engine.fired.set(false);
            engine.deadline.set(Some(Instant::now() + self.timeout));
            let out = with_lookup(vars, || {
                engine.context.with(|ctx| -> Result<String, String> {
                    let f = engine
                        .call
                        .clone()
                        .restore(&ctx)
                        .map_err(|e| caught(&ctx, e))?;
                    f.call::<_, String>((phase, body))
                        .map_err(|e| caught(&ctx, e))
                })
            });
            engine.deadline.set(None);
            let fired = engine.fired.get();
            match out {
                Ok(json) => {
                    let parsed: Value = serde_json::from_str(&json).unwrap_or(Value::Null);
                    let list = parsed
                        .get(0)
                        .and_then(Value::as_array)
                        .cloned()
                        .unwrap_or_default();
                    let text = parsed.get(1).and_then(Value::as_str).map(str::to_string);
                    Ok((actions(&list), text))
                }
                Err(message) => {
                    let outcome = if fired {
                        "timeout"
                    } else if message.contains("out of memory") {
                        "memory"
                    } else {
                        "error"
                    };
                    if outcome != "error" {
                        // an engine stopped midway is not used again
                        engines.remove(&self.id);
                    }
                    Err(Failure { outcome, message })
                }
            }
        })
    }

    fn failed() -> Reply {
        Reply::message(500, "script failed")
    }

    /// Replaces the answer: its status and headers now, its body in the
    /// body phase. Returns the body bytes wanted.
    fn replace(
        &self,
        req: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
        reply: Reply,
    ) -> Option<usize> {
        let _ = resp.set_status(reply.status);
        for h in BODY_HEADERS {
            resp.remove_header(h);
        }
        for (k, v) in reply.headers {
            if resp.insert_header(k.clone(), v.as_str()).is_err() {
                log::warn!("{NAME}: header {k} is not valid: not set");
            }
        }
        ctx.script.retain(|(id, _)| *id != self.id);
        ctx.script.push((
            self.id,
            Box::new(Pending::of(req, resp, Some(reply.body), None)),
        ));
        Some(0)
    }
}

impl Plugin for Script {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        // after http-callout (405): its variables are there
        400
    }
    fn request_body_limit(&self) -> Option<usize> {
        self.read_body.then_some(self.max_body)
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        if !self.phases.request {
            return Outcome::Continue;
        }
        let result = {
            let vars = |n: &str| crate::vars::get(n, req, ctx).map(|v| v.into_owned());
            self.invoke("request", None, req.route_id, &vars)
        };
        let actions = match result {
            Ok((a, _)) => a,
            Err(_) if self.fail => return Outcome::Reply(Self::failed()),
            Err(_) => return Outcome::Continue,
        };
        for a in actions {
            match a {
                Action::SetHeader(k, v) => ctx.set_request_header(&k, &[v]),
                Action::RemoveHeader(k) => ctx.set_request_header(&k, &[]),
                Action::Var(k, v) => set_var(ctx, k, v),
                Action::Path(p) => {
                    // the query stays, unless the new path has one
                    ctx.upstream_uri = Some(match req.query {
                        Some(q) if !p.contains('?') => format!("{p}?{q}"),
                        _ => p,
                    })
                }
                Action::Respond(reply) => {
                    ctx.script_answered.push(self.id);
                    return Outcome::Reply(reply);
                }
                Action::Status(_) => {
                    log::warn!("{NAME}: setStatus is for the response phase");
                }
            }
        }
        Outcome::Continue
    }
    fn on_response(&self) -> bool {
        self.phases.response || self.phases.body || self.phases.log
    }
    fn header_filter(
        &self,
        req: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) -> Option<usize> {
        if ctx.script_answered.contains(&self.id) {
            return None;
        }
        if self.phases.response {
            let result = {
                let vars = |n: &str| crate::vars::get_response(n, req, ctx, resp);
                self.invoke("response", None, req.route_id, &vars)
            };
            let actions = match result {
                Ok((a, _)) => a,
                Err(_) if self.fail => return self.replace(req, resp, ctx, Self::failed()),
                Err(_) => vec![],
            };
            for a in actions {
                match a {
                    Action::SetHeader(k, v) => {
                        if resp.insert_header(k.clone(), v.as_str()).is_err() {
                            log::warn!("{NAME}: header {k} is not valid: not set");
                        }
                    }
                    Action::RemoveHeader(k) => {
                        resp.remove_header(k.as_str());
                    }
                    Action::Var(k, v) => set_var(ctx, k, v),
                    Action::Status(s) => {
                        let _ = resp.set_status(s);
                    }
                    Action::Respond(reply) => return self.replace(req, resp, ctx, reply),
                    Action::Path(_) => {
                        log::warn!("{NAME}: setPath is for the request phase");
                    }
                }
            }
        }
        if !self.phases.body {
            return None;
        }
        let encoding = resp
            .headers
            .get("content-encoding")
            .and_then(|v| v.to_str().ok())
            .map(str::to_string);
        for h in BODY_HEADERS {
            resp.remove_header(h);
        }
        ctx.script.retain(|(id, _)| *id != self.id);
        ctx.script
            .push((self.id, Box::new(Pending::of(req, resp, None, encoding))));
        Some(self.max_body)
    }
    fn body_filter(&self, body: &mut Vec<u8>, ctx: &mut PluginCtx) {
        let Some(i) = ctx.script.iter().position(|(id, _)| *id == self.id) else {
            return;
        };
        let (_, pending) = ctx.script.remove(i);
        if let Some(reply) = pending.reply {
            *body = reply.into_bytes();
            return;
        }
        if let Some(enc) = &pending.encoding {
            match super::response_rewrite::decode(enc, body) {
                Some(plain) => *body = plain,
                None => {
                    log::warn!("{NAME}: body skipped, cannot decode content encoding {enc}");
                    return;
                }
            }
        }
        let text = String::from_utf8_lossy(body).into_owned();
        let info = pending.info();
        let result = {
            let vars = |n: &str| crate::vars::get_response(n, &info, ctx, &pending.resp);
            self.invoke("body", Some(&text), &pending.route_id, &vars)
        };
        match result {
            Ok((actions, new)) => {
                for a in actions {
                    if let Action::Var(k, v) = a {
                        set_var(ctx, k, v);
                    }
                }
                if let Some(new) = new {
                    *body = new.into_bytes();
                }
            }
            Err(_) if self.fail => *body = Self::failed().body.into_bytes(),
            Err(_) => {}
        }
    }
    fn log(&self, req: &RequestInfo, ctx: &mut PluginCtx) {
        if !self.phases.log {
            return;
        }
        let vars = |n: &str| crate::plugins::observability::var_text(n, req, ctx);
        let _ = self.invoke("log", None, req.route_id, &vars);
    }
}

#[cfg(test)]
#[path = "script_tests.rs"]
mod tests;
