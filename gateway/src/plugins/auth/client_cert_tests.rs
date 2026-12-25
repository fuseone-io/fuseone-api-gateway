// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

use super::*;
use crate::plugins::testutil::{block_on, Req};
use crate::plugins::RequestBody;
use crate::tls::testcert::{self, ca, client, client_published, intermediate};
use crate::tls::{ClientTls, ClientVerify};
use std::sync::atomic::{AtomicUsize, Ordering};

type Pair = (String, String);

fn plugin(conf: Value) -> ClientCert {
    ClientCert::from_conf(&conf).unwrap()
}

fn x509(pem: &str) -> X509 {
    X509::from_pem(pem.as_bytes()).unwrap()
}

/// A connection whose handshake gave `cert` (`verify`: nginx's result).
fn tls(cert: Option<&Pair>, verify: &str, client: Option<ClientVerify>) -> ClientTls {
    ClientTls::new(
        Some("api.test".into()),
        client.map(Arc::new),
        verify.into(),
        cert.map(|c| x509(&c.0)),
        vec![],
    )
}

/// The status of the plugin's answer (0: let through) and the context.
fn run(p: &ClientCert, req: &Req, mut ctx: PluginCtx) -> (u16, PluginCtx) {
    let out = block_on(p.access_io(&req.info(), &mut ctx, &Consumers::default()));
    let status = match out {
        Outcome::Continue => 0,
        Outcome::Reply(r) => r.status,
    };
    (status, ctx)
}

fn with_tls(t: ClientTls) -> PluginCtx {
    PluginCtx {
        tls: Some(t),
        ..Default::default()
    }
}

fn var<'a>(ctx: &'a PluginCtx, name: &str) -> Option<&'a str> {
    ctx.vars
        .iter()
        .find(|(k, _)| k == name)
        .map(|(_, v)| v.as_str())
}

/// A request on a route of its own: tests run at once, and the metric is
/// the process's.
fn rq(route: &str) -> Req {
    let mut r = Req::get("/x");
    r.route_id = route.into();
    r
}

fn outcome_count(route: &str, outcome: &str) -> u64 {
    metrics()
        .client_certs
        .with_label_values(&[route, outcome])
        .get()
}

#[test]
fn config_checks() {
    let (ca_pem, _) = ca("Test CA");
    for (conf, msg) in [
        (json!({"source": "file"}), "source \"file\""),
        (json!({"source": "header"}), "ca is required"),
        (json!({"source": "body", "ca": "nope"}), "not a PEM"),
        (
            json!({"cn_match": {"var": "a", "body_field": "b"}}),
            "one of var or body_field",
        ),
        (json!({"rejected_code": 99}), "rejected_code"),
        (json!({"revocation": {"mode": "ldap"}}), "crl or ocsp"),
        (
            json!({"revocation": {"endpoints": ["ldap://x/crl"]}}),
            "http or https",
        ),
        (
            json!({"revocation": {"use_certificate_endpoints": false}}),
            "needs endpoints",
        ),
        (
            json!({"revocation": {"on_unavailable": "maybe"}}),
            "fail or pass",
        ),
        (
            json!({"source": "header", "ca": ca_pem, "trusted_addresses": ["x"]}),
            "client-cert",
        ),
    ] {
        let e = ClientCert::from_conf(&conf).err().unwrap_or_default();
        assert!(e.contains(msg), "{conf}: {e}");
    }
    assert!(
        ClientCert::from_conf(&json!({})).is_ok(),
        "the handshake's check"
    );
}

#[test]
fn the_handshake_certificate_is_checked_and_described() {
    let root = ca("Test CA");
    let alice = client("alice", &root, 30, 0x42);
    let p = plugin(json!({}));
    let req = rq("the_handshake_certificate_is_checked_and");
    let (status, ctx) = run(&p, &req, with_tls(tls(Some(&alice), "SUCCESS", None)));
    assert_eq!(status, 0);
    assert_eq!(var(&ctx, "client_cert_cn"), Some("alice"));
    assert_eq!(
        var(&ctx, "client_cert_dn"),
        Some("CN=alice,O=FuseOne Test,C=BR")
    );
    assert_eq!(var(&ctx, "client_cert_serial"), Some("42"));
    assert_eq!(
        var(&ctx, "client_cert_x5t_s256"),
        Some(x5t_s256(&x509(&alice.0)).as_str())
    );
    assert_eq!(x5t_s256(&x509(&alice.0)).len(), 43, "base64url of 32 bytes");

    // the handshake let it through unverified (skip_mtls_uri_regex): refused
    let (status, _) = run(&p, &req, with_tls(tls(Some(&alice), "FAILED:x", None)));
    assert_eq!(status, 401);
    let before = outcome_count("the_handshake_certificate_is_checked_and", "missing");
    let (status, _) = run(&p, &req, with_tls(tls(None, "NONE", None)));
    assert_eq!(status, 401);
    let (status, _) = run(&p, &req, PluginCtx::default());
    assert_eq!(status, 401, "plain HTTP");
    assert_eq!(
        outcome_count("the_handshake_certificate_is_checked_and", "missing"),
        before + 2
    );
    let optional = plugin(json!({"required": false}));
    assert_eq!(run(&optional, &req, with_tls(tls(None, "NONE", None))).0, 0);

    // a ca of its own is checked even when the handshake's passed
    let other = ca("Other CA");
    let strict = plugin(json!({"ca": other.0, "rejected_code": 403, "rejected_msg": "no"}));
    assert_eq!(
        run(&strict, &req, with_tls(tls(Some(&alice), "SUCCESS", None))).0,
        403
    );
}

#[test]
fn expired_certificates_are_refused_unless_validity_is_not_checked() {
    let root = ca("Test CA");
    let old = client("alice", &root, -2, 2);
    let req = header_rq("expired_certificates_are_refused_unless_", &old);
    let checks = plugin(json!({"source": "header", "ca": root.0}));
    let before = outcome_count("expired_certificates_are_refused_unless_", "expired");
    assert_eq!(run(&checks, &req, PluginCtx::default()).0, 401);
    assert_eq!(
        outcome_count("expired_certificates_are_refused_unless_", "expired"),
        before + 1
    );
    let lenient = plugin(json!({"source": "header", "ca": root.0, "check_validity": false}));
    assert_eq!(run(&lenient, &req, PluginCtx::default()).0, 0);
    // without a ca of its own, the handshake's certificate is checked too
    let tls_only = plugin(json!({}));
    let ctx = with_tls(tls(Some(&old), "SUCCESS", None));
    assert_eq!(
        run(
            &tls_only,
            &rq("expired_certificates_are_refused_unless_"),
            ctx
        )
        .0,
        401
    );
}

#[test]
fn headers_carry_the_certificate_in_the_forms_proxies_use() {
    let root = ca("Test CA");
    let issuing = intermediate("Issuing CA", &root);
    let bob = client("bob", &issuing, 30, 3);
    let p = plugin(json!({"source": "header", "header": "X-Client-Cert", "ca": root.0}));
    let chain = format!("{}{}", bob.0, issuing.0);
    let escaped = crate::plugins::auth::openid_connect::escape_uri(&chain);
    let der = x509(&bob.0).to_der().unwrap();
    let b64 = base64::engine::general_purpose::STANDARD.encode(&der);
    let req = rq("headers_carry_the_certificate_in_the_for").header("x-client-cert", &escaped);
    let (status, ctx) = run(&p, &req, PluginCtx::default());
    assert_eq!(status, 0, "URL-encoded PEM with its chain");
    assert_eq!(var(&ctx, "client_cert_cn"), Some("bob"));
    // DER has no room for the chain: the intermediate is missing
    let req = rq("headers_carry_the_certificate_in_the_for").header("x-client-cert", &b64);
    assert_eq!(run(&p, &req, PluginCtx::default()).0, 401);
    let alice = client("alice", &root, 30, 4);
    let b64 = base64::engine::general_purpose::STANDARD.encode(x509(&alice.0).to_der().unwrap());
    let req = rq("headers_carry_the_certificate_in_the_for").header("x-client-cert", &b64);
    assert_eq!(
        run(&p, &req, PluginCtx::default()).0,
        0,
        "Cloudflare's base64 DER"
    );

    let before = outcome_count("headers_carry_the_certificate_in_the_for", "invalid");
    let req =
        rq("headers_carry_the_certificate_in_the_for").header("x-client-cert", "not a certificate");
    assert_eq!(run(&p, &req, PluginCtx::default()).0, 401);
    assert_eq!(
        outcome_count("headers_carry_the_certificate_in_the_for", "invalid"),
        before + 1
    );
}

#[test]
fn header_certificates_are_taken_only_from_trusted_peers() {
    let root = ca("Test CA");
    let alice = client("alice", &root, 30, 5);
    let p = plugin(json!({"source": "header", "ca": root.0, "trusted_addresses": ["10.0.0.0/8"]}));
    let req = header_rq("header_certificates_are_taken_only_from_", &alice);
    let before = outcome_count(
        "header_certificates_are_taken_only_from_",
        "untrusted_source",
    );
    assert_eq!(
        run(&p, &req.with_ip("192.0.2.1"), PluginCtx::default()).0,
        401
    );
    assert_eq!(
        outcome_count(
            "header_certificates_are_taken_only_from_",
            "untrusted_source"
        ),
        before + 1
    );
    let req = header_rq("header_certificates_are_taken_only_from_", &alice).with_ip("10.1.2.3");
    assert_eq!(run(&p, &req, PluginCtx::default()).0, 0);
}

fn with_body(body: Value) -> PluginCtx {
    PluginCtx {
        request_body: Some(RequestBody {
            data: body.to_string().into(),
            complete: true,
            declared: None,
        }),
        ..Default::default()
    }
}

#[test]
fn body_certificates_and_the_username_they_must_name() {
    let root = ca("Test CA");
    let cert = client("acme.devices.example", &root, 30, 6);
    let p = plugin(json!({
        "source": "body", "ca": root.0, "required": false,
        "cn_match": {"body_field": "username"}, "cn_first_label": true
    }));
    assert_eq!(p.request_body_limit(), Some(65536));
    let req = rq("body_certificates_and_the_username_they_");
    let ok = json!({"certificate": crate::plugins::auth::openid_connect::escape_uri(&cert.0), "username": "acme"});
    assert_eq!(run(&p, &req, with_body(ok)).0, 0);
    let tabbed = cert.0.trim_end().replace('\n', "\n\t");
    let other = json!({"certificate": tabbed, "username": "globex"});
    let before = outcome_count("body_certificates_and_the_username_they_", "mismatch");
    assert_eq!(run(&p, &req, with_body(other)).0, 401);
    assert_eq!(
        outcome_count("body_certificates_and_the_username_they_", "mismatch"),
        before + 1
    );
    // no certificate in the body: let through, as it is not required
    assert_eq!(run(&p, &req, with_body(json!({"username": "acme"}))).0, 0);
    let required = plugin(json!({"source": "body", "ca": root.0}));
    assert_eq!(
        run(&required, &req, with_body(json!({"username": "acme"}))).0,
        401
    );
}

#[test]
fn subjects_allowed_blocked_and_matched_with_a_variable() {
    let root = ca("Test CA");
    let alice = client("alice", &root, 30, 7);
    let ctx = || with_tls(tls(Some(&alice), "SUCCESS", None));
    let req = rq("subjects_allowed_blocked_and_matched_wit");
    assert_eq!(
        run(&plugin(json!({"blocked_cn": ["alice"]})), &req, ctx()).0,
        401
    );
    assert_eq!(
        run(&plugin(json!({"allowed_cn": ["bob"]})), &req, ctx()).0,
        401
    );
    assert_eq!(
        run(
            &plugin(json!({"allowed_cn": ["bob", "alice"]})),
            &req,
            ctx()
        )
        .0,
        0
    );
    let by_header = plugin(json!({"cn_match": {"var": "$http_x_user"}}));
    assert_eq!(
        run(&by_header, &req.clone_with("x-user", "alice"), ctx()).0,
        0
    );
    assert_eq!(
        run(&by_header, &req.clone_with("x-user", "bob"), ctx()).0,
        401
    );
    assert_eq!(
        run(&by_header, &req, ctx()).0,
        401,
        "nothing to compare with"
    );
}

impl Req {
    fn clone_with(&self, k: &'static str, v: &str) -> Req {
        let mut r = Req::get(&self.path);
        r.headers = self.headers.clone();
        r.header(k, v)
    }
}

fn jwt(claims: Value) -> String {
    let b = |v: &Value| base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(v.to_string());
    format!("{}.{}.sig", b(&json!({"alg": "RS256"})), b(&claims))
}

#[test]
fn tokens_bound_to_the_certificate() {
    let root = ca("Test CA");
    let alice = client("alice", &root, 30, 8);
    let thumb = x5t_s256(&x509(&alice.0));
    let p = plugin(json!({"token_binding": {}}));
    let ctx = || with_tls(tls(Some(&alice), "SUCCESS", None));
    let bearer = |claims| format!("Bearer {}", jwt(claims));
    let req = rq("tokens_bound_to_the_certificate").header(
        "authorization",
        &bearer(json!({"cnf": {"x5t#S256": thumb}})),
    );
    assert_eq!(run(&p, &req, ctx()).0, 0);
    let req = rq("tokens_bound_to_the_certificate")
        .header("authorization", &bearer(json!({"x5t#S256": thumb})));
    assert_eq!(run(&p, &req, ctx()).0, 0, "top-level, as Gravitee reads it");
    let other = x5t_s256(&x509(&client("bob", &root, 30, 9).0));
    let before = outcome_count("tokens_bound_to_the_certificate", "unbound");
    let req = rq("tokens_bound_to_the_certificate").header(
        "authorization",
        &bearer(json!({"cnf": {"x5t#S256": other}})),
    );
    assert_eq!(run(&p, &req, ctx()).0, 401);
    assert_eq!(
        run(&p, &rq("tokens_bound_to_the_certificate"), ctx()).0,
        401,
        "no token"
    );
    let req = rq("tokens_bound_to_the_certificate").header("authorization", "Bearer garbage");
    assert_eq!(run(&p, &req, ctx()).0, 401);
    assert_eq!(
        outcome_count("tokens_bound_to_the_certificate", "unbound"),
        before + 3
    );
    let own = plugin(json!({"token_binding": {"header": "X-Token"}}));
    let req = rq("tokens_bound_to_the_certificate")
        .header("x-token", &jwt(json!({"cnf": {"x5t#S256": thumb}})));
    assert_eq!(
        run(&own, &req, ctx()).0,
        0,
        "a bare token in another header"
    );
}

// ---- revocation ----------------------------------------------------------

/// An HTTP server answering every request with `answer(path, body)`:
/// (status, body). Its base URL and the number of requests it got.
fn bin_server(
    answer: impl Fn(&str, &[u8]) -> (u16, Vec<u8>) + Send + 'static,
) -> (String, Arc<AtomicUsize>) {
    use std::io::{Read, Write};
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let base = format!("http://{}", listener.local_addr().unwrap());
    let hits = Arc::new(AtomicUsize::new(0));
    let count = hits.clone();
    std::thread::spawn(move || {
        for conn in listener.incoming() {
            let Ok(mut conn) = conn else { continue };
            let mut buf = Vec::new();
            let mut chunk = [0u8; 8192];
            let (path, body) = loop {
                let n = conn.read(&mut chunk).unwrap_or(0);
                if n == 0 {
                    break (String::new(), Vec::new());
                }
                buf.extend_from_slice(&chunk[..n]);
                let Some(end) = buf.windows(4).position(|w| w == b"\r\n\r\n") else {
                    continue;
                };
                let head = String::from_utf8_lossy(&buf[..end]).to_string();
                let len = head
                    .lines()
                    .find_map(|l| {
                        let (k, v) = l.split_once(':')?;
                        k.eq_ignore_ascii_case("content-length")
                            .then(|| v.trim().parse::<usize>().ok())?
                    })
                    .unwrap_or(0);
                if buf.len() >= end + 4 + len {
                    let path = head
                        .split_whitespace()
                        .nth(1)
                        .unwrap_or_default()
                        .to_string();
                    break (path, buf[end + 4..end + 4 + len].to_vec());
                }
            };
            count.fetch_add(1, Ordering::SeqCst);
            let (status, out) = answer(&path, &body);
            let head = format!(
                "HTTP/1.1 {status} X\r\nconnection: close\r\ncontent-length: {}\r\n\r\n",
                out.len()
            );
            let _ = conn.write_all(head.as_bytes());
            let _ = conn.write_all(&out);
        }
    });
    (base, hits)
}

/// Each revocation test uses its own URLs: the cache is the process's.
fn header_req(cert: &Pair) -> Req {
    let pem = crate::plugins::auth::openid_connect::escape_uri(&cert.0);
    Req::get("/x").header("ssl-client-cert", &pem)
}

/// As header_req, on a route of its own.
fn header_rq(route: &str, cert: &Pair) -> Req {
    let mut r = header_req(cert);
    r.route_id = route.into();
    r
}

#[test]
fn crl_revokes_and_is_kept_until_it_is_due() {
    let root = ca("CRL CA");
    let crl = testcert::crl(&root, &[11], 1, None);
    let (base, hits) = bin_server(move |_, _| (200, crl.clone()));
    let url = format!("{base}/ca.crl");
    let good = client_published("alice", &root, 10, Some(&url), None);
    let bad = client_published("mallory", &root, 11, Some(&url), None);
    let p = plugin(json!({"source": "header", "ca": root.0, "revocation": {}}));
    assert_eq!(
        run(
            &p,
            &header_rq("crl_revokes_and_is_kept_until_it_is_due", &good),
            PluginCtx::default()
        )
        .0,
        0
    );
    let before = outcome_count("crl_revokes_and_is_kept_until_it_is_due", "revoked");
    assert_eq!(
        run(
            &p,
            &header_rq("crl_revokes_and_is_kept_until_it_is_due", &bad),
            PluginCtx::default()
        )
        .0,
        401
    );
    assert_eq!(
        outcome_count("crl_revokes_and_is_kept_until_it_is_due", "revoked"),
        before + 1
    );
    assert_eq!(hits.load(Ordering::SeqCst), 1, "fetched once, then cached");
    // without a cache, every check fetches it
    let fresh = plugin(json!({"source": "header", "ca": root.0,
                              "revocation": {"cache_ttl": 0, "endpoints": [format!("{base}/nocache.crl")]}}));
    run(
        &fresh,
        &header_rq("crl_revokes_and_is_kept_until_it_is_due", &good),
        PluginCtx::default(),
    );
    run(
        &fresh,
        &header_rq("crl_revokes_and_is_kept_until_it_is_due", &good),
        PluginCtx::default(),
    );
    assert_eq!(hits.load(Ordering::SeqCst), 3);
}

#[test]
fn crls_must_be_signed_by_the_issuer_and_current() {
    let root = ca("Signed CRL CA");
    let impostor = ca("Signed CRL CA");
    let forged = testcert::crl(&root, &[], 1, Some(&impostor));
    let overdue = testcert::crl(&root, &[], -1, None);
    // another issuer's name, though signed with the same key
    let elsewhere = testcert::crl(&ca("Another CA"), &[], 1, Some(&root));
    let (base, _) = bin_server(move |path, _| {
        let crl = match path {
            "/forged.crl" => &forged,
            "/elsewhere.crl" => &elsewhere,
            _ => &overdue,
        };
        (200, crl.clone())
    });
    let alice = client("alice", &root, 30, 12);
    for path in ["/forged.crl", "/overdue.crl", "/elsewhere.crl"] {
        let conf = |pass: bool| {
            json!({"source": "header", "ca": root.0, "revocation": {
                "endpoints": [format!("{base}{path}")], "use_certificate_endpoints": false,
                "on_unavailable": if pass { "pass" } else { "fail" }}})
        };
        let before = outcome_count(
            "crls_must_be_signed_by_the_issuer_and_cu",
            "revocation_unavailable",
        );
        assert_eq!(
            run(
                &plugin(conf(false)),
                &header_rq("crls_must_be_signed_by_the_issuer_and_cu", &alice),
                PluginCtx::default()
            )
            .0,
            401,
            "{path}"
        );
        assert_eq!(
            outcome_count(
                "crls_must_be_signed_by_the_issuer_and_cu",
                "revocation_unavailable"
            ),
            before + 1
        );
        assert_eq!(
            run(
                &plugin(conf(true)),
                &header_rq("crls_must_be_signed_by_the_issuer_and_cu", &alice),
                PluginCtx::default()
            )
            .0,
            0,
            "{path}"
        );
    }
}

#[test]
fn revocation_endpoints_in_order_and_hosts_allowed() {
    let root = ca("Endpoint CA");
    let crl = testcert::crl(&root, &[13], 1, None);
    let (base, hits) = bin_server(move |path, _| {
        if path == "/down.crl" {
            (503, Vec::new())
        } else {
            (200, crl.clone())
        }
    });
    let embedded = format!("{base}/embedded.crl");
    let bad = client_published("mallory", &root, 13, Some(&embedded), None);
    // the configured one fails, the certificate's answers
    let p = plugin(json!({"source": "header", "ca": root.0,
                          "revocation": {"endpoints": [format!("{base}/down.crl")]}}));
    assert_eq!(run(&p, &header_req(&bad), PluginCtx::default()).0, 401);
    assert_eq!(hits.load(Ordering::SeqCst), 2);
    // a host not allowed is never called
    let unlisted = format!("{base}/unlisted.crl");
    let alice = client_published("alice", &root, 14, Some(&unlisted), None);
    let p = plugin(json!({"source": "header", "ca": root.0,
                          "revocation": {"allowed_hosts": ["pki.example.com"]}}));
    assert_eq!(
        run(&p, &header_req(&alice), PluginCtx::default()).0,
        401,
        "unavailable"
    );
    assert_eq!(hits.load(Ordering::SeqCst), 2);
    let p = plugin(json!({"source": "header", "ca": root.0,
                          "revocation": {"allowed_hosts": ["127.0.0.1"], "on_unavailable": "pass"}}));
    assert_eq!(
        run(&p, &header_req(&bad), PluginCtx::default()).0,
        401,
        "revoked"
    );
}

#[test]
fn ocsp_answers_are_checked_and_kept() {
    let root = ca("OCSP CA");
    let impostor = ca("OCSP CA");
    let good = client("alice", &root, 30, 21);
    let revoked = client("mallory", &root, 30, 22);
    let unknown = client("eve", &root, 30, 23);
    let forged = client("trudy", &root, 30, 24);
    let answers: HashMap<String, Vec<u8>> = [
        ("/alice", testcert::ocsp(&root, &good.0, 0, 1, None)),
        ("/mallory", testcert::ocsp(&root, &revoked.0, 1, 1, None)),
        ("/eve", testcert::ocsp(&root, &unknown.0, 2, 1, None)),
        (
            "/trudy",
            testcert::ocsp(&root, &forged.0, 0, 1, Some(&impostor)),
        ),
    ]
    .into_iter()
    .map(|(k, v)| (k.to_string(), v))
    .collect();
    let seen = Arc::new(Mutex::new(Vec::new()));
    let kept = seen.clone();
    let (base, hits) = bin_server(move |path, body| {
        kept.lock().unwrap().push(body.to_vec());
        (200, answers.get(path).cloned().unwrap_or_default())
    });
    let check = |cert: &Pair, name: &str| {
        let p = plugin(json!({"source": "header", "ca": root.0, "revocation": {
            "mode": "ocsp", "endpoints": [format!("{base}/{name}")],
            "use_certificate_endpoints": false}}));
        run(
            &p,
            &header_rq("ocsp_answers_are_checked_and_kept", cert),
            PluginCtx::default(),
        )
        .0
    };
    assert_eq!(check(&good, "alice"), 0);
    // the request names the certificate
    let asked = OcspRequest::from_der(&seen.lock().unwrap()[0]);
    assert!(asked.is_ok(), "an OCSP request was posted");
    assert_eq!(check(&revoked, "mallory"), 401);
    let before = outcome_count(
        "ocsp_answers_are_checked_and_kept",
        "revocation_unavailable",
    );
    assert_eq!(check(&unknown, "eve"), 401);
    assert_eq!(check(&forged, "trudy"), 401, "signed by another key");
    assert_eq!(
        outcome_count(
            "ocsp_answers_are_checked_and_kept",
            "revocation_unavailable"
        ),
        before + 2
    );
    let calls = hits.load(Ordering::SeqCst);
    assert_eq!(check(&good, "alice"), 0);
    assert_eq!(
        hits.load(Ordering::SeqCst),
        calls,
        "kept until its nextUpdate"
    );
    // the responder named in the certificate
    let published = client_published("zoe", &root, 25, None, Some(&format!("{base}/zoe")));
    let p = plugin(json!({"source": "header", "ca": root.0, "revocation": {"mode": "ocsp"}}));
    assert_eq!(
        run(
            &p,
            &header_rq("ocsp_answers_are_checked_and_kept", &published),
            PluginCtx::default()
        )
        .0,
        401,
        "no answer for zoe"
    );
}

#[test]
fn revocation_of_handshake_certificates_uses_the_entry_cas() {
    let root = ca("Handshake CA");
    let crl = testcert::crl(&root, &[31], 1, None);
    let (base, _) = bin_server(move |_, _| (200, crl.clone()));
    let url = format!("{base}/hs.crl");
    let bad = client_published("mallory", &root, 31, Some(&url), None);
    let good = client_published("alice", &root, 32, Some(&url), None);
    let entry = || ClientVerify::parse(&json!({"ca": root.0})).unwrap();
    let p = plugin(json!({"revocation": {}}));
    let req = rq("revocation_of_handshake_certificates_use");
    assert_eq!(
        run(
            &p,
            &req,
            with_tls(tls(Some(&good), "SUCCESS", Some(entry())))
        )
        .0,
        0
    );
    assert_eq!(
        run(
            &p,
            &req,
            with_tls(tls(Some(&bad), "SUCCESS", Some(entry())))
        )
        .0,
        401
    );
}

#[test]
fn decode_reads_the_forms_and_refuses_garbage() {
    let root = ca("Decode CA");
    let alice = client("alice", &root, 30, 41);
    assert!(decode(&alice.0).is_some());
    assert!(decode("%2").is_none());
    assert!(decode("").is_none());
    assert!(decode("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----").is_none());
    assert_eq!(token_thumbprint("Bearer a.b"), None);
    assert_eq!(token_thumbprint(""), None);
}

#[test]
fn envoy_forwarded_client_cert_is_read() {
    let root = ca("XFCC CA");
    let issuing = intermediate("XFCC Issuing", &root);
    let bob = client("bob", &issuing, 30, 51);
    let esc = crate::plugins::auth::openid_connect::escape_uri;
    let chain = format!("{}{}", bob.0, issuing.0);
    let p = plugin(json!({"source": "header", "header": "x-forwarded-client-cert", "ca": root.0}));
    // a hop before, then the nearest proxy's element with Cert and Chain
    let xfcc = format!(
        "By=spiffe://a;Hash=00;Cert=\"{}\",By=spiffe://b;Hash=11;Subject=\"CN=bob\";Cert=\"{}\";Chain=\"{}\"",
        esc(&client("mallory", &ca("Other"), 30, 52).0),
        esc(&bob.0),
        esc(&chain)
    );
    let req = rq("envoy_forwarded_client_cert_is_read").header("x-forwarded-client-cert", &xfcc);
    let (status, ctx) = run(&p, &req, PluginCtx::default());
    assert_eq!(status, 0, "the chain brings the intermediate");
    assert_eq!(var(&ctx, "client_cert_cn"), Some("bob"));
    // Cert alone lacks the intermediate
    let only = format!("Hash=11;Cert=\"{}\"", esc(&bob.0));
    let req = rq("envoy_forwarded_client_cert_is_read").header("x-forwarded-client-cert", &only);
    assert_eq!(run(&p, &req, PluginCtx::default()).0, 401);
    let alice = client("alice", &root, 30, 53);
    let only = format!("Hash=11;Cert=\"{}\"", esc(&alice.0));
    let req = rq("envoy_forwarded_client_cert_is_read").header("x-forwarded-client-cert", &only);
    assert_eq!(run(&p, &req, PluginCtx::default()).0, 0);
}

// ---- revocation cache ----------------------------------------------------

fn cost(key: &str, size: usize) -> usize {
    size + key.len() + SLOT_BYTES
}

fn ocsp(c: &mut Cache, key: &str, now: Instant) -> Option<bool> {
    match c.get(key, now) {
        Some(Entry::Ocsp(r)) => Some(r),
        _ => None,
    }
}

#[test]
fn revocation_cache_counts_what_it_holds_as_it_changes() {
    let now = Instant::now();
    let later = now + Duration::from_secs(60);
    let mut c = Cache::new(1 << 20);
    c.put("a".into(), Entry::Ocsp(false), 10, later);
    c.put("bb".into(), Entry::Ocsp(true), 20, later);
    assert_eq!(c.bytes, cost("a", 10) + cost("bb", 20));
    // the same key again replaces it, counted once
    c.put("a".into(), Entry::Ocsp(true), 30, later);
    assert_eq!(c.bytes, cost("a", 30) + cost("bb", 20));
    assert_eq!(ocsp(&mut c, "a", now), Some(true));
    // an expired entry is not served, and no longer counted
    assert_eq!(ocsp(&mut c, "bb", later), None);
    assert_eq!(c.bytes, cost("a", 30));
    assert_eq!(c.map.len(), 1);
}

#[test]
fn revocation_cache_puts_out_the_least_recently_used() {
    let now = Instant::now();
    let later = now + Duration::from_secs(60);
    let mut c = Cache::new(3 * cost("k0", 0));
    for k in ["k0", "k1", "k2"] {
        c.put(k.into(), Entry::Ocsp(false), 0, later);
    }
    // k0 used since: k1 is the one put out for k3
    assert!(ocsp(&mut c, "k0", now).is_some());
    c.put("k3".into(), Entry::Ocsp(false), 0, later);
    assert!(ocsp(&mut c, "k1", now).is_none());
    for k in ["k0", "k2", "k3"] {
        assert!(ocsp(&mut c, k, now).is_some(), "{k}");
    }
    assert_eq!(c.bytes, 3 * cost("k0", 0));
    // one that needs room for two puts out two
    c.put("bg".into(), Entry::Ocsp(true), cost("k0", 0), later);
    assert_eq!(c.map.len(), 2);
    assert!(ocsp(&mut c, "bg", now).is_some());
    assert!(c.bytes <= c.budget);
    // larger than the whole budget: not kept, and nothing put out for it
    c.put("huge".into(), Entry::Ocsp(true), c.budget, later);
    assert!(ocsp(&mut c, "huge", now).is_none());
    assert_eq!(c.map.len(), 2);
}

#[test]
fn revocation_cache_counts_its_own_bookkeeping() {
    // key String + slot, the LRU node's two links, the map's key and node pointers
    let node = std::mem::size_of::<(String, Slot)>() + 4 * std::mem::size_of::<usize>();
    assert!(SLOT_BYTES >= node, "{SLOT_BYTES} < {node}");
}

#[test]
fn revocation_cache_stores_in_constant_time() {
    let now = Instant::now();
    let later = now + Duration::from_secs(60);
    let mut c = Cache::new(usize::MAX);
    for i in 0..100_000 {
        c.put(format!("issuer-{i:090}"), Entry::Ocsp(false), 0, later);
    }
    // the previous store swept the map on every put: ~3 s for these 20k
    let start = Instant::now();
    for i in 0..20_000 {
        c.put(format!("more-{i:092}"), Entry::Ocsp(false), 0, later);
    }
    assert!(
        start.elapsed() < Duration::from_millis(500),
        "{:?}",
        start.elapsed()
    );
    assert_eq!(c.map.len(), 120_000);
}

#[test]
fn a_body_buffered_for_a_larger_reader_still_meets_max_body_size() {
    let root = ca("Example CA");
    let cert = client("alice", &root, 30, 9);
    let req = rq("body-read-limit");
    let body = json!({"certificate":cert.0, "username":"alice"});
    let size = body.to_string().len();
    for (limit, expected) in [(size, 0), (size - 1, 413)] {
        let p = plugin(json!({"source":"body","ca":root.0,"max_body_size":limit}));
        assert_eq!(run(&p, &req, with_body(body.clone())).0, expected);
    }
}
