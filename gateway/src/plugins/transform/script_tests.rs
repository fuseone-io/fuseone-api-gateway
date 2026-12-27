// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

use super::*;
use crate::plugins::testutil::Req;
use serde_json::json;

fn plugin(conf: Value) -> Script {
    Script::from_conf(&conf).unwrap_or_else(|e| panic!("{e:?}"))
}

fn source(src: &str) -> Script {
    plugin(json!({ "source": src }))
}

fn request(p: &Script, req: &Req) -> (Outcome, PluginCtx) {
    let mut ctx = PluginCtx::default();
    let out = p.access(&req.info(), &mut ctx, &Consumers::default());
    (out, ctx)
}

fn header<'a>(ctx: &'a PluginCtx, name: &str) -> Option<&'a str> {
    ctx.set_headers
        .iter()
        .find(|(k, _)| k.eq_ignore_ascii_case(name))
        .map(|(_, v)| v.as_str())
}

fn reply(out: Outcome) -> Reply {
    match out {
        Outcome::Reply(r) => r,
        Outcome::Continue => panic!("the request went on"),
    }
}

#[test]
fn the_request_phase_reads_the_request_and_changes_it() {
    let p = source(
        r#"
        function request(r) {
            r.setHeader("X-Seen", [r.method, r.path, r.query, r.host, r.routeId,
                r.header("X-Tenant"), r.arg("id"), r.cookie("s"), r.var("uri")].join("|"));
            r.removeHeader("X-Drop");
            r.setVar("tier", r.header("x-tenant") === "acme" ? "gold" : "free");
            r.setPath("/v2" + r.path);
        }"#,
    );
    let req = Req::get("/orders?id=7")
        .header("x-tenant", "acme")
        .header("cookie", "s=abc");
    let (out, ctx) = request(&p, &req);
    assert_eq!(out, Outcome::Continue);
    assert_eq!(
        header(&ctx, "x-seen"),
        Some("GET|/orders|id=7|api.example.com|r1|acme|7|abc|/orders")
    );
    assert!(ctx.remove_headers.iter().any(|h| h == "X-Drop"));
    let r = Req::get("/");
    assert_eq!(
        crate::vars::get("ctx_tier", &r.info(), &ctx).as_deref(),
        Some("gold")
    );
    assert_eq!(ctx.upstream_uri.as_deref(), Some("/v2/orders?id=7"));
}

#[test]
fn the_request_phase_can_answer() {
    let p = source(
        r#"
        function request(r) {
            if (!r.header("x-tenant")) return r.respond(400, {message: "tenant required"});
            if (r.header("x-tenant") === "old")
                return r.respond(410, "gone", {"Retry-After": "60"});
        }"#,
    );
    let r = reply(request(&p, &Req::get("/")).0);
    assert_eq!(r.status, 400);
    assert_eq!(r.body, r#"{"message":"tenant required"}"#);
    assert!(r
        .headers
        .contains(&("content-type".into(), "application/json".into())));
    let r = reply(request(&p, &Req::get("/").header("x-tenant", "old")).0);
    assert_eq!((r.status, r.body.as_str()), (410, "gone"));
    assert!(r.headers.contains(&("Retry-After".into(), "60".into())));
    assert_eq!(
        request(&p, &Req::get("/").header("x-tenant", "acme")).0,
        Outcome::Continue
    );
}

#[test]
fn an_answer_of_its_own_skips_its_response_phases() {
    let p = source(
        r#"
        function request(r) { return r.respond(403, "no"); }
        function response(r) { r.setHeader("x-response", "ran"); }
        function body(r, text) { return "rewritten"; }"#,
    );
    let (out, mut ctx) = request(&p, &Req::get("/"));
    assert_eq!(reply(out).status, 403);
    let mut resp = ResponseHeader::build(403, None).unwrap();
    assert_eq!(
        p.header_filter(&Req::get("/").info(), &mut resp, &mut ctx),
        None
    );
    assert!(resp.headers.get("x-response").is_none());
}

/// The response header phase of `p` on a 200 with `x-order`.
fn response(p: &Script, ctx: &mut PluginCtx) -> (Option<usize>, ResponseHeader) {
    let mut resp = ResponseHeader::build(200, None).unwrap();
    resp.insert_header("x-order", "o-7").unwrap();
    resp.insert_header("content-length", "11").unwrap();
    ctx.upstream_status = Some(200);
    let limit = p.header_filter(&Req::get("/pay").info(), &mut resp, ctx);
    (limit, resp)
}

#[test]
fn the_response_phase_reads_the_answer_and_changes_it() {
    let p = source(
        r#"
        function response(r) {
            r.setHeader("X-Seen", r.status + "|" + r.responseHeader("X-Order") + "|" + r.path);
            r.removeHeader("x-order");
            if (r.var("ctx_tier") === "gold") r.setStatus(203);
        }"#,
    );
    let mut ctx = PluginCtx::default();
    ctx.vars.push(("tier".into(), "gold".into()));
    let (limit, resp) = response(&p, &mut ctx);
    assert_eq!(limit, None, "the body is left alone");
    assert_eq!(resp.status.as_u16(), 203);
    assert_eq!(resp.headers["x-seen"], "200|o-7|/pay");
    assert!(resp.headers.get("x-order").is_none());
}

#[test]
fn the_response_phase_can_replace_the_answer() {
    let p = source(
        r#"
        function response(r) {
            if (r.responseHeader("x-order") === "o-7") r.respond(451, {message: "blocked"});
        }"#,
    );
    let mut ctx = PluginCtx::default();
    let (limit, resp) = response(&p, &mut ctx);
    assert_eq!(resp.status.as_u16(), 451);
    assert_eq!(resp.headers["content-type"], "application/json");
    assert!(resp.headers.get("content-length").is_none());
    let mut body = b"upstream...".to_vec();
    body.truncate(limit.expect("the body is replaced"));
    p.body_filter(&mut body, &mut ctx);
    assert_eq!(body, br#"{"message":"blocked"}"#);
}

#[test]
fn the_body_phase_rewrites_the_answer() {
    let p = source(
        r#"
        function body(r, text) {
            const doc = JSON.parse(text);
            delete doc.secret;
            doc.status = r.status;
            return JSON.stringify(doc);
        }"#,
    );
    let mut ctx = PluginCtx::default();
    let (limit, resp) = response(&p, &mut ctx);
    assert_eq!(limit, Some(1 << 20));
    assert!(resp.headers.get("content-length").is_none());
    let mut body = br#"{"id": 1, "secret": "s3"}"#.to_vec();
    p.body_filter(&mut body, &mut ctx);
    assert_eq!(body, br#"{"id":1,"status":200}"#);

    // a compressed answer is decoded first
    let mut ctx = PluginCtx::default();
    let mut resp = ResponseHeader::build(200, None).unwrap();
    resp.insert_header("content-encoding", "gzip").unwrap();
    ctx.upstream_status = Some(200);
    p.header_filter(&Req::get("/").info(), &mut resp, &mut ctx);
    assert!(resp.headers.get("content-encoding").is_none());
    let mut gz = flate2::write::GzEncoder::new(Vec::new(), flate2::Compression::fast());
    std::io::Write::write_all(&mut gz, br#"{"id": 2, "secret": 1}"#).unwrap();
    let mut body = gz.finish().unwrap();
    p.body_filter(&mut body, &mut ctx);
    assert_eq!(body, br#"{"id":2,"status":200}"#);
}

fn count(route: &str, phase: &str, outcome: &str) -> u64 {
    crate::metrics::metrics()
        .scripts
        .with_label_values(&[route, phase, outcome])
        .get()
}

#[test]
fn the_log_phase_runs_after_the_answer() {
    let p = source(r#"function log(r) { r.log("served", r.status, r.path); }"#);
    assert!(p.on_response());
    let mut req = Req::get("/x");
    req.route_id = "script-log".into();
    let before = count("script-log", "log", "ok");
    let mut ctx = PluginCtx {
        upstream_status: Some(200),
        ..Default::default()
    };
    p.log(&req.info(), &mut ctx);
    assert_eq!(count("script-log", "log", "ok"), before + 1);
}

#[test]
fn a_script_that_runs_too_long_is_stopped() {
    let src = "function request(r) { for (;;) {} }";
    let mut req = Req::get("/");
    req.route_id = "script-timeout".into();
    let before = count("script-timeout", "request", "timeout");
    let p = plugin(json!({"source": src, "timeout_ms": 20}));
    let started = Instant::now();
    let r = reply(request(&p, &req).0);
    assert!(started.elapsed() < Duration::from_secs(2));
    assert_eq!(r.status, 500);
    assert_eq!(count("script-timeout", "request", "timeout"), before + 1);
    // on_error continue lets the request through
    let p = plugin(json!({"source": src, "timeout_ms": 20, "on_error": "continue"}));
    assert_eq!(request(&p, &req).0, Outcome::Continue);
}

#[test]
fn a_script_stopped_midway_gets_a_fresh_engine() {
    let p = plugin(json!({"timeout_ms": 20, "source": r#"
        let n = 0;
        function request(r) {
            n++;
            r.setHeader("x-n", String(n));
            if (r.header("x-loop")) for (;;) {}
        }"#}));
    assert_eq!(header(&request(&p, &Req::get("/")).1, "x-n"), Some("1"));
    reply(request(&p, &Req::get("/").header("x-loop", "1")).0);
    assert_eq!(header(&request(&p, &Req::get("/")).1, "x-n"), Some("1"));
}

#[test]
fn engines_of_scripts_gone_are_dropped() {
    let src = "function request(r) {}";
    let a = source(src);
    request(&a, &Req::get("/"));
    let with_a = engines_on_this_thread();
    drop(a);
    let b = source(src);
    request(&b, &Req::get("/"));
    assert_eq!(
        engines_on_this_thread(),
        with_a,
        "a's engine made room for b's"
    );
}

#[test]
fn a_script_that_takes_too_much_memory_is_stopped_and_recovers() {
    // 32 MiB, bounded: past the 4 MiB allowed, well within the time
    let p = plugin(
        json!({"memory_limit_mb": 4, "timeout_ms": 1000, "source": r#"
        function request(r) {
            if (r.header("x-grow")) {
                const a = [];
                for (let i = 0; i < 512; i++) a.push("x".repeat(65536) + i);
            }
            r.setHeader("x-ok", "1");
        }"#}),
    );
    let mut req = Req::get("/").header("x-grow", "1");
    req.route_id = "script-memory".into();
    let before = count("script-memory", "request", "memory");
    let r = reply(request(&p, &req).0);
    assert_eq!(r.status, 500);
    assert_eq!(count("script-memory", "request", "memory"), before + 1);
    // the next request gets a fresh engine
    let (out, ctx) = request(&p, &Req::get("/"));
    assert_eq!(out, Outcome::Continue);
    assert_eq!(header(&ctx, "x-ok"), Some("1"));
}

#[test]
fn errors_fail_the_request_unless_told_otherwise() {
    let p = source(r#"function request(r) { throw new Error("boom"); }"#);
    let r = reply(request(&p, &Req::get("/")).0);
    assert_eq!(r.status, 500);
    assert!(!r.body.contains("boom"), "the error is logged, not sent");
    let p = plugin(json!({"source": "function request(r) { null.x; }", "on_error": "continue"}));
    assert_eq!(request(&p, &Req::get("/")).0, Outcome::Continue);
}

#[test]
fn scripts_have_no_way_out() {
    let p = source(
        r#"
        function request(r) {
            r.setHeader("x-globals", [typeof require, typeof fetch, typeof std, typeof os,
                typeof process, typeof XMLHttpRequest, typeof setTimeout].join(","));
        }"#,
    );
    let (_, ctx) = request(&p, &Req::get("/"));
    assert_eq!(
        header(&ctx, "x-globals"),
        Some("undefined,undefined,undefined,undefined,undefined,undefined,undefined")
    );
}

#[test]
fn an_engine_is_kept_per_thread() {
    let p = source("let n = 0; function request(r) { n++; r.setHeader('x-n', String(n)); }");
    let (_, a) = request(&p, &Req::get("/"));
    let (_, b) = request(&p, &Req::get("/"));
    assert_eq!(
        (header(&a, "x-n"), header(&b, "x-n")),
        (Some("1"), Some("2"))
    );
    // another plugin has its own
    let q = source("let n = 0; function request(r) { n++; r.setHeader('x-n', String(n)); }");
    assert_eq!(header(&request(&q, &Req::get("/")).1, "x-n"), Some("1"));
}

#[test]
fn request_bodies_are_read_when_asked() {
    let src = "function request(r) { r.setHeader('x-amount', String(JSON.parse(r.body).amount)); }";
    let p = plugin(json!({"source": src, "read_request_body": true}));
    assert_eq!(p.request_body_limit(), Some(1 << 20));
    assert_eq!(source(src).request_body_limit(), None);
    let mut ctx = PluginCtx {
        request_body: Some(crate::plugins::RequestBody {
            data: bytes::Bytes::from_static(br#"{"amount": 10}"#),
            complete: true,
            declared: Some(14),
        }),
        ..Default::default()
    };
    p.access(&Req::get("/").info(), &mut ctx, &Consumers::default());
    assert_eq!(header(&ctx, "x-amount"), Some("10"));
}

#[test]
fn configurations_are_checked() {
    let bad = |c: Value| Script::from_conf(&c).is_err();
    assert!(bad(json!({})));
    assert!(
        bad(json!({"source": "function request(r) {"})),
        "a syntax error"
    );
    assert!(bad(json!({"source": "const x = 1;"})), "no phase function");
    assert!(bad(
        json!({"source": "function request(r) {}", "timeout_ms": 0})
    ));
    assert!(bad(
        json!({"source": "function request(r) {}", "timeout_ms": 5000})
    ));
    assert!(bad(
        json!({"source": "function request(r) {}", "memory_limit_mb": 0})
    ));
    assert!(bad(
        json!({"source": "function request(r) {}", "on_error": "maybe"})
    ));
    // code at the top level runs once, when the engine loads
    assert!(bad(json!({"source": "throw 1; function request(r) {}"})));
    assert!(
        bad(json!({"source": "for (;;) {} function request(r) {}"})),
        "a load that never ends"
    );
    assert!(!bad(
        json!({"source": "function log(r) {}", "timeout_ms": 1000, "memory_limit_mb": 256})
    ));
}

#[test]
fn review_one_content_type() {
    let p = source(
        r#"function request(r){return r.respond(200,{hello:"example"},{"Content-Type":"application/json"});}"#,
    );
    let r = reply(request(&p, &Req::get("/")).0);
    assert_eq!(
        r.headers
            .iter()
            .filter(|(n, _)| n.eq_ignore_ascii_case("content-type"))
            .count(),
        1
    );
}

#[test]
fn review151_script_selects_one_content_type() {
    let p = source(
        r#"function request(r){return r.respond(200,{x:1},{"Content-Type":"text/plain","content-type":"application/json"});}"#,
    );
    let r = reply(request(&p, &Req::get("/")).0);
    assert_eq!(
        r.headers,
        [("content-type".to_owned(), "application/json".to_owned())]
    );
}
