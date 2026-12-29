// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

use super::*;
use crate::plugins::testutil::Req;
use crate::plugins::{Consumer, RequestBody};
use serde_json::json;
use std::sync::Arc;

fn plugin(conf: Value) -> ClientIpAllowlist {
    ClientIpAllowlist::from_conf(&conf).unwrap()
}

fn err(conf: Value) -> String {
    match ClientIpAllowlist::from_conf(&conf) {
        Err(BuildError::Invalid(e)) => e,
        other => panic!("expected an invalid config, got {other:?}"),
    }
}

fn on(route: &str, ip: &str) -> Req {
    let mut r = Req::get("/api").with_ip(ip);
    r.route_id = route.into();
    r
}

fn with_body(body: &str, complete: bool) -> PluginCtx {
    PluginCtx {
        request_body: Some(RequestBody {
            data: body.to_string().into(),
            complete,
            declared: None,
        }),
        ..Default::default()
    }
}

/// The status and error key, or (0, "") when the request went on.
fn run(p: &ClientIpAllowlist, req: &Req, ctx: &mut PluginCtx) -> (u16, String) {
    match p.access(&req.info(), ctx, &Consumers::default()) {
        Outcome::Continue => (0, String::new()),
        Outcome::Reply(r) => {
            let v: Value = serde_json::from_str(&r.body).unwrap();
            (r.status, v["error_key"].as_str().unwrap().to_string())
        }
    }
}

fn oauth(id: &str) -> PluginCtx {
    let mut ctx = PluginCtx::default();
    ctx.vars.push((OAUTH_CLIENT_ID_VAR.into(), id.into()));
    ctx
}

fn count(route: &str, outcome: &str) -> u64 {
    metrics()
        .client_ip_allowlist
        .with_label_values(&[route, outcome])
        .get()
}

fn rules() -> Value {
    json!([
        {"client_id": "app-a", "ips": "10.0.0.1, 200.10.0.0/24;2001:db8::/32"},
        {"client_id": " app-b ", "ips": ["192.168.0.7"]},
        {"client_id": "app-b", "ips": "172.16.0.0/12"},
        {"client_id": "locked", "ips": []}
    ])
}

#[test]
fn config_checks() {
    let ok = plugin(json!({"rules": rules()}));
    assert_eq!(ok.source, Source::Oauth);
    assert_eq!(ok.unknown, Unknown::Deny);
    assert_eq!(ok.code, 403);
    assert_eq!(
        ok.request_body_limit(),
        None,
        "reads the body only for token requests"
    );
    assert_eq!(
        plugin(json!({"rules": [], "client_id_source": "token_request"})).request_body_limit(),
        Some(16384)
    );
    assert!(err(json!({})).contains("rules"));
    assert!(
        err(json!({"rules": [{"client_id": "a", "ips": "10.0.0.1, nope"}]}))
            .contains("rules: a: invalid ip address: nope")
    );
    assert!(
        err(json!({"rules": [{"client_id": "a", "ips": "10.0.0.0/33"}]})).contains("10.0.0.0/33")
    );
    assert!(
        err(json!({"rules": [{"client_id": "  ", "ips": "10.0.0.1"}]}))
            .contains("client_id must not be empty")
    );
    assert!(err(json!({"rules": [], "client_id_source": "var"})).contains("needs client_id_var"));
    assert!(
        err(json!({"rules": [], "client_id_var": "x"})).contains("only for client_id_source var")
    );
    assert!(err(json!({"rules": [], "max_body_size": 10}))
        .contains("only for client_id_source token_request"));
    assert!(
        err(json!({"rules": [], "client_id_source": "token_request", "max_body_size": 0}))
            .contains("max_body_size")
    );
    assert!(err(json!({"rules": [], "rejected_code": 200})).contains("rejected_code"));
    assert!(err(json!({"rules": [], "client_id_source": "header"})).contains("client-ip-allowlist"));
    assert!(
        err(json!({"rules": [], "unknown_client_action": "ALLOW"})).contains("client-ip-allowlist")
    );
    assert!(err(json!({"rules": [], "ip_source": "header"})).contains("ip_source"));
    assert!(err(json!({"rules": [{"client_id": "a", "ips": "10.0.0.1", "x": 1}]})).contains("x"));
}

#[test]
fn each_client_calls_from_its_addresses() {
    let p = plugin(json!({"rules": rules()}));
    let r = "ipallow-each";
    for ip in [
        "10.0.0.1",
        "200.10.0.99",
        "2001:db8:5::1",
        "::ffff:10.0.0.1",
    ] {
        assert_eq!(
            run(&p, &on(r, ip), &mut oauth("app-a")),
            (0, "".into()),
            "{ip}"
        );
    }
    let forbidden = (403, "CLIENT_IP_ALLOWLIST_FORBIDDEN".to_string());
    for ip in ["10.0.0.2", "200.10.1.1", "2001:db9::1", "not-an-ip", ""] {
        assert_eq!(run(&p, &on(r, ip), &mut oauth("app-a")), forbidden, "{ip}");
    }
    // repeated rows add up, and the registered id was trimmed
    assert_eq!(run(&p, &on(r, "192.168.0.7"), &mut oauth("app-b")).0, 0);
    assert_eq!(run(&p, &on(r, "172.20.1.1"), &mut oauth("app-b")).0, 0);
    // requests are not trimmed
    assert_eq!(
        run(&p, &on(r, "192.168.0.7"), &mut oauth(" app-b")),
        (403, "CLIENT_IP_ALLOWLIST_UNKNOWN_CLIENT".into())
    );
    // case matters
    assert_eq!(run(&p, &on(r, "10.0.0.1"), &mut oauth("APP-A")).0, 403);
    // a client with no address is denied everything
    assert_eq!(run(&p, &on(r, "10.0.0.1"), &mut oauth("locked")), forbidden);
    assert_eq!(count(r, "ok"), 6);
    assert_eq!(count(r, "forbidden"), 6);
    assert_eq!(count(r, "unknown_client"), 2);
}

#[test]
fn refusals_name_the_error_and_the_context_the_client() {
    let p = plugin(json!({"rules": rules(), "rejected_code": 451}));
    let mut ctx = oauth("app-a");
    let req = on("ipallow-ctx", "10.9.9.9");
    match p.access(&req.info(), &mut ctx, &Consumers::default()) {
        Outcome::Reply(r) => {
            assert_eq!(r.status, 451);
            let v: Value = serde_json::from_str(&r.body).unwrap();
            assert_eq!(v["error_key"], "CLIENT_IP_ALLOWLIST_FORBIDDEN");
            assert_eq!(
                v["message"],
                "Your IP address is not allowed for this client"
            );
            assert_eq!(
                r.headers,
                vec![("content-type".to_string(), "application/json".to_string())]
            );
        }
        other => panic!("{other:?}"),
    }
    let var = |k: &str| {
        ctx.vars
            .iter()
            .find(|(n, _)| n == k)
            .map(|(_, v)| v.clone())
    };
    assert_eq!(
        var("client_ip_allowlist_client_id").as_deref(),
        Some("app-a")
    );
    assert_eq!(
        var("client_ip_allowlist_client_ip").as_deref(),
        Some("10.9.9.9")
    );
    // without a client id: 401, whatever rejected_code says
    assert_eq!(
        run(
            &p,
            &on("ipallow-ctx", "10.0.0.1"),
            &mut PluginCtx::default()
        ),
        (401, "CLIENT_IP_ALLOWLIST_NO_CLIENT_ID".into())
    );
    assert_eq!(
        run(&p, &on("ipallow-ctx", "10.0.0.1"), &mut oauth("")).0,
        401,
        "empty id"
    );
}

#[test]
fn unknown_clients_pass_when_allowed() {
    let p = plugin(json!({"rules": rules(), "unknown_client_action": "allow"}));
    let r = "ipallow-unknown";
    assert_eq!(run(&p, &on(r, "8.8.8.8"), &mut oauth("other")).0, 0);
    // the registered ones are still held to their addresses
    assert_eq!(run(&p, &on(r, "8.8.8.8"), &mut oauth("app-a")).0, 403);
    assert_eq!(count(r, "unknown_allowed"), 1);
}

#[test]
fn the_address_is_the_one_real_ip_set() {
    let p = plugin(json!({"rules": rules()}));
    let mut ctx = oauth("app-a");
    ctx.client_ip = Some("10.0.0.1".into());
    assert_eq!(run(&p, &on("ipallow-real", "9.9.9.9"), &mut ctx).0, 0);
    // a forwarded header the client wrote is not read
    let req = on("ipallow-real", "9.9.9.9").header("x-forwarded-for", "10.0.0.1");
    assert_eq!(run(&p, &req, &mut oauth("app-a")).0, 403);
}

#[test]
fn consumer_and_variable_sources() {
    let p = plugin(json!({"rules": rules(), "client_id_source": "consumer"}));
    let mut ctx = PluginCtx {
        consumer: Some(Arc::new(Consumer {
            username: "app-a".into(),
            group_id: None,
            custom_id: None,
            plugins: Vec::new(),
            error: None,
            raw: None,
            service: None,
        })),
        ..Default::default()
    };
    assert_eq!(run(&p, &on("ipallow-src", "10.0.0.1"), &mut ctx).0, 0);
    assert_eq!(
        run(&p, &on("ipallow-src", "10.0.0.1"), &mut oauth("app-a")).0,
        401,
        "no consumer"
    );

    let p = plugin(
        json!({"rules": rules(), "client_id_source": "var", "client_id_var": "$http_x_client"}),
    );
    let req = on("ipallow-src", "10.0.0.1").header("x-client", "app-a");
    assert_eq!(run(&p, &req, &mut PluginCtx::default()).0, 0);
    let req = on("ipallow-src", "10.0.0.1").header("x-client", "app-b");
    assert_eq!(run(&p, &req, &mut PluginCtx::default()).0, 403);
    assert_eq!(
        run(
            &p,
            &on("ipallow-src", "10.0.0.1"),
            &mut PluginCtx::default()
        )
        .0,
        401
    );
}

// ---- token_request ----

fn b64(s: &str) -> String {
    base64::engine::general_purpose::STANDARD.encode(s)
}

fn assertion(claims: Value) -> String {
    let url = base64::engine::general_purpose::URL_SAFE_NO_PAD;
    format!(
        "{}.{}.sig",
        url.encode(r#"{"alg":"RS256"}"#),
        url.encode(claims.to_string())
    )
}

fn token(query: &str) -> Req {
    let mut r = Req::get(&format!("/realms/r/protocol/openid-connect/token{query}"))
        .method("POST")
        .with_ip("10.0.0.1")
        .header(
            "content-type",
            "application/x-www-form-urlencoded; charset=UTF-8",
        );
    r.route_id = "ipallow-token".into();
    r
}

/// The client id read from a token request, or the error key.
fn read(req: &Req, body: &str) -> Result<String, &'static str> {
    token_request(&req.info(), body.as_bytes()).map_err(|(r, _)| r.key())
}

const INVALID: Result<String, &str> = Err("CLIENT_IP_ALLOWLIST_INVALID_REQUEST");

#[test]
fn token_requests_name_their_client() {
    let cc = "grant_type=client_credentials";
    let ok = |s: &str| Ok(s.to_string());
    let basic = |user: &str| format!("Basic {}", b64(user));
    // Basic, form, assertion (iss and sub), and agreeing combinations
    assert_eq!(
        read(&token("").header("authorization", &basic("app-a:s")), cc),
        ok("app-a")
    );
    assert_eq!(
        read(&token("").header("authorization", &basic("app-a:")), cc),
        ok("app-a"),
        "empty secret"
    );
    assert_eq!(
        read(&token(""), &format!("{cc}&client_id=app-a&client_secret=s")),
        ok("app-a")
    );
    let jwt = assertion(json!({"iss": "app-a", "sub": "app-a", "aud": "x"}));
    let form = format!("{cc}&client_assertion_type=jwt-bearer&client_assertion={jwt}");
    assert_eq!(read(&token(""), &form), ok("app-a"));
    assert_eq!(
        read(&token(""), &format!("{form}&client_id=app-a")),
        ok("app-a")
    );
    assert_eq!(
        read(
            &token("").header("authorization", &basic("app-a:s")),
            &format!("{cc}&client_id=app-a")
        ),
        ok("app-a")
    );
    // lowercase scheme, unpadded base64, a Bearer is no client authentication
    let unpadded = basic("ab:c")
        .trim_end_matches('=')
        .replacen("Basic", "basic", 1);
    assert_eq!(
        read(&token("").header("authorization", &unpadded), cc),
        ok("ab")
    );
    assert_eq!(
        read(
            &token("").header("authorization", "Bearer x"),
            &format!("{cc}&client_id=app-a")
        ),
        ok("app-a")
    );
    // the field names are decoded, and so are the values
    assert_eq!(
        read(&token(""), &format!("{cc}&client%5Fid=app%2Da")),
        ok("app-a")
    );
    assert_eq!(
        read(&token(""), &format!("{cc}&client_id=+app-b+")),
        ok(" app-b ")
    );
    // the client parameters that are not client ids are ignored elsewhere
    assert_eq!(
        read(&token("?scope=openid"), &format!("{cc}&client_id=app-a")),
        ok("app-a")
    );
}

#[test]
fn ambiguous_token_requests_are_refused() {
    let cc = "grant_type=client_credentials";
    let basic = |user: &str| format!("Basic {}", b64(user));
    let mismatch: Result<String, &str> = Err("CLIENT_IP_ALLOWLIST_CLIENT_ID_MISMATCH");
    let a = |b: &str| read(&token("").header("authorization", &basic(b)), cc);
    assert_eq!(
        read(
            &token("").header("authorization", &basic("app-a:s")),
            &format!("{cc}&client_id=app-b")
        ),
        mismatch
    );
    let jwt = assertion(json!({"iss": "app-a", "sub": "app-b"}));
    assert_eq!(
        read(&token(""), &format!("{cc}&client_assertion={jwt}")),
        mismatch
    );
    let jwt = assertion(json!({"iss": "app-b"}));
    assert_eq!(
        read(
            &token(""),
            &format!("{cc}&client_id=app-a&client_assertion={jwt}")
        ),
        mismatch
    );
    // the Basic id with % or +, without ':', not base64
    assert_eq!(a("app%2Da:s"), INVALID);
    assert_eq!(a("app+a:s"), INVALID);
    assert_eq!(a("app-a"), INVALID);
    assert_eq!(
        read(&token("").header("authorization", "Basic !!!"), cc),
        INVALID
    );
    // two Authorization headers
    let two = token("")
        .header("authorization", &basic("app-a:s"))
        .header("authorization", &basic("app-a:s"));
    assert_eq!(read(&two, cc), INVALID);
    // repeated fields, bad escapes, an unreadable assertion
    for form in [
        format!("{cc}&client_id=a&client_id=a"),
        format!("{cc}&grant_type=client_credentials&client_id=a"),
        format!("{cc}&client_assertion=x.e30.s&client_assertion=x.e30.s"),
        format!("{cc}&client_id=a%"),
        format!("{cc}&client_id=a%4"),
        format!("{cc}&client_id=a%zz"),
        format!("{cc}&client_id=%ff"),
        format!("{cc}&client_assertion=nope"),
        format!("{cc}&client_assertion=x.W10.s"),
    ] {
        assert_eq!(read(&token(""), &form), INVALID, "{form}");
    }
    // client parameters in the query string, decoded names included
    for q in [
        "?client_id=a",
        "?grant_type=password",
        "?client%5Fsecret=x",
        "?client_assertion_type=x",
        "?x=%zz",
    ] {
        assert_eq!(
            read(&token(q), &format!("{cc}&client_id=a")),
            INVALID,
            "{q}"
        );
    }
}

#[test]
fn token_requests_need_a_supported_grant() {
    let unsupported: Result<String, &str> = Err("CLIENT_IP_ALLOWLIST_UNSUPPORTED_GRANT");
    for grant in [
        "client_credentials",
        "authorization_code",
        "refresh_token",
        "password",
        "urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Atoken-exchange",
        "urn:ietf:params:oauth:grant-type:device_code",
        "urn:openid:params:grant-type:ciba",
    ] {
        assert_eq!(
            read(&token(""), &format!("grant_type={grant}&client_id=a")),
            Ok("a".into())
        );
    }
    for form in [
        "grant_type=urn:ietf:params:oauth:grant-type:uma-ticket&client_id=a",
        "grant_type=&client_id=a",
        "grant_type=Client_Credentials&client_id=a",
        "client_id=a",
        "",
    ] {
        assert_eq!(read(&token(""), form), unsupported, "{form}");
    }
    // a body that is not a form is not read
    let mut json = token("");
    json.headers
        .insert("content-type", "application/json".parse().unwrap());
    assert_eq!(
        read(&json, "grant_type=client_credentials&client_id=a"),
        unsupported
    );
    assert_eq!(
        read(&token(""), "grant_type=client_credentials"),
        Err("CLIENT_IP_ALLOWLIST_NO_CLIENT_ID")
    );
}

#[test]
fn token_request_route() {
    let p =
        plugin(json!({"rules": rules(), "client_id_source": "token_request", "max_body_size": 64}));
    let form = "grant_type=client_credentials&client_id=app-a";
    let r = "ipallow-token";
    assert_eq!(
        run(&p, &token(""), &mut with_body(form, true)),
        (0, "".into())
    );
    assert_eq!(
        run(
            &p,
            &token("").with_ip("8.8.8.8"),
            &mut with_body(form, true)
        )
        .0,
        403
    );
    assert_eq!(
        run(&p, &token(""), &mut with_body(form, false)),
        (413, "CLIENT_IP_ALLOWLIST_BODY_TOO_LARGE".into())
    );
    assert_eq!(
        run(&p, &token("?client_id=app-a"), &mut with_body(form, true)),
        (400, "CLIENT_IP_ALLOWLIST_INVALID_REQUEST".into())
    );
    assert_eq!(
        run(&p, &token(""), &mut PluginCtx::default()),
        (400, "CLIENT_IP_ALLOWLIST_UNSUPPORTED_GRANT".into()),
        "no body"
    );
    // the CORS preflight goes on, other methods are checked
    assert_eq!(
        run(&p, &token("").method("OPTIONS"), &mut PluginCtx::default()).0,
        0
    );
    assert_eq!(
        run(&p, &token("").method("GET"), &mut PluginCtx::default()).0,
        400
    );
    assert_eq!(count(r, "preflight"), 1);
    assert_eq!(count(r, "too_large"), 1);
    // OPTIONS is only special for token requests
    let p = plugin(json!({"rules": rules()}));
    assert_eq!(
        run(
            &p,
            &on("ipallow-opt", "1.1.1.1").method("OPTIONS"),
            &mut oauth("app-a")
        )
        .0,
        403
    );
}

#[test]
fn a_token_body_buffered_for_a_larger_reader_still_meets_max_body_size() {
    let p = plugin(json!({"rules":rules(),"client_id_source":"token_request","max_body_size":32}));
    let form = "grant_type=client_credentials&client_id=app-a";
    // The proxy has already buffered the full request for a second plugin.
    assert!(form.len() > p.request_body_limit().unwrap());
    let mut req = token("");
    req.route_id = "shared-body-token".into();
    assert_eq!(run(&p, &req, &mut with_body(form, true)).0, 413);
}
