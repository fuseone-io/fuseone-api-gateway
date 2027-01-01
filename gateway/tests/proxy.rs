// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! End-to-end tests: run the gateway binary against an echo upstream and
//! check behavior over real sockets.

use serde_json::{json, Value};
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicU16, AtomicUsize, Ordering};
use std::thread;
use std::time::{Duration, Instant};

/// Minimal HTTP/1.1 upstream that answers every request with a JSON echo of
/// its method, path and headers. Supports keep-alive.
fn start_echo_upstream() -> u16 {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    thread::spawn(move || {
        for stream in listener.incoming().flatten() {
            thread::spawn(move || serve_connection(stream));
        }
    });
    port
}

fn serve_connection(stream: TcpStream) {
    let mut reader = BufReader::new(stream.try_clone().unwrap());
    let mut out = stream;
    loop {
        let mut request_line = String::new();
        if reader.read_line(&mut request_line).unwrap_or(0) == 0 {
            return;
        }
        let mut parts = request_line.split_whitespace();
        let method = parts.next().unwrap_or_default().to_string();
        let path = parts.next().unwrap_or_default().to_string();
        let mut headers = serde_json::Map::new();
        let mut content_length = 0usize;
        loop {
            let mut line = String::new();
            if reader.read_line(&mut line).unwrap_or(0) == 0 {
                return;
            }
            let line = line.trim_end();
            if line.is_empty() {
                break;
            }
            if let Some((k, v)) = line.split_once(':') {
                let k = k.trim().to_ascii_lowercase();
                if k == "content-length" {
                    content_length = v.trim().parse().unwrap_or(0);
                }
                // Forwarded is a list. Echo the equivalent comma-joined value.
                if k == "forwarded" {
                    if let Some(previous) = headers.get(&k).and_then(Value::as_str) {
                        let joined = format!("{previous}, {}", v.trim());
                        headers.insert(k, Value::String(joined));
                        continue;
                    }
                }
                headers.insert(k, Value::String(v.trim().to_string()));
            }
        }
        let mut body = vec![0; content_length];
        if content_length > 0 && reader.read_exact(&mut body).is_err() {
            return;
        }
        if headers.get("transfer-encoding").and_then(Value::as_str) == Some("chunked") {
            loop {
                let mut size = String::new();
                if reader.read_line(&mut size).unwrap_or(0) == 0 {
                    return;
                }
                let n = usize::from_str_radix(size.trim(), 16).unwrap_or(0);
                let mut chunk = vec![0; n + 2];
                if reader.read_exact(&mut chunk).is_err() {
                    return;
                }
                if n == 0 {
                    break;
                }
                body.extend_from_slice(&chunk[..n]);
            }
        }
        let body = String::from_utf8_lossy(&body).into_owned();
        let payload =
            json!({"method": method, "path": path, "headers": headers, "body": body}).to_string();
        // /status/<code>/... answers with that status; /chunked/... streams
        // the payload in two chunks; /gzip/... sends it gzip-encoded.
        let status = path
            .strip_prefix("/status/")
            .and_then(|r| r.get(..3))
            .unwrap_or("200");
        let response = if path.starts_with("/gzip/") {
            let mut enc = flate2::write::GzEncoder::new(Vec::new(), flate2::Compression::fast());
            enc.write_all(payload.as_bytes()).unwrap();
            let gz = enc.finish().unwrap();
            let head = format!(
                "HTTP/1.1 {status} X\r\ncontent-type: application/json\r\ncontent-encoding: gzip\r\ncontent-length: {}\r\n\r\n",
                gz.len()
            );
            if out.write_all(&[head.as_bytes(), &gz].concat()).is_err() {
                return;
            }
            continue;
        } else if path.starts_with("/chunked/") {
            let (a, b) = payload.split_at(payload.len() / 2);
            format!(
                "HTTP/1.1 {status} X\r\ncontent-type: application/json\r\ntransfer-encoding: chunked\r\n\r\n\
                 {:x}\r\n{a}\r\n{:x}\r\n{b}\r\n0\r\n\r\n",
                a.len(),
                b.len()
            )
        } else {
            // a forward-auth service: hands out the user it authenticated
            let user = if path.contains("/auth/") {
                "x-user-id: u-42\r\n"
            } else {
                ""
            };
            // /vary/... answers varying on the encoding
            let vary = if path.contains("/vary/") {
                "vary: Accept-Encoding\r\n"
            } else {
                ""
            };
            format!(
                "HTTP/1.1 {status} X\r\ncontent-type: application/json\r\n{user}{vary}content-length: {}\r\n\r\n{}",
                payload.len(),
                payload
            )
        };
        if out.write_all(response.as_bytes()).is_err() {
            return;
        }
    }
}

/// A port for the gateway to listen on. Ports come from a per-process
/// counter below Linux's ephemeral range (32768+), so parallel tests never get
/// the same one and client connections cannot take it.
///
/// The port is deliberately not probed with a bind: a probing listener can
/// outlive its close inside a sibling test's fork (before exec), accept a
/// readiness probe and make a test start before its gateway listens.
fn free_port() -> u16 {
    static NEXT: AtomicU16 = AtomicU16::new(0);
    let base = 20000 + (std::process::id() % 1000) as u16 * 10;
    base + NEXT.fetch_add(1, Ordering::Relaxed) % 2000
}

/// True once the gateway answers HTTP on `port` (any status). A bare TCP
/// connect is not enough: see [`free_port`].
fn answers_http(port: u16) -> bool {
    let Ok(mut s) = TcpStream::connect(("127.0.0.1", port)) else {
        return false;
    };
    s.set_read_timeout(Some(Duration::from_millis(500)))
        .unwrap();
    if s.write_all(b"GET /__ready HTTP/1.1\r\nHost: ready\r\nConnection: close\r\n\r\n")
        .is_err()
    {
        return false;
    }
    let mut buf = [0u8; 12];
    s.read_exact(&mut buf).is_ok() && buf.starts_with(b"HTTP/1.1 ")
}

struct Gateway {
    child: Child,
    base: String,
    metrics: String,
    config: PathBuf,
    _dir: tempfile::TempDir,
}

impl Drop for Gateway {
    fn drop(&mut self) {
        // A gateway that exited on its own is a bug: say how it ended.
        if let Ok(Some(status)) = self.child.try_wait() {
            eprintln!(
                "gateway {} exited before the test ended: {status}",
                self.base
            );
        }
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

fn write_config(path: &Path, v: &Value) {
    let tmp = path.with_extension("tmp");
    std::fs::write(&tmp, v.to_string()).unwrap();
    std::fs::rename(tmp, path).unwrap();
}

fn start_gateway(config: Value) -> Gateway {
    start_gateway_with(config, &[])
}

fn start_gateway_with(config: Value, extra: &[&str]) -> Gateway {
    gateway_with_stderr(config, extra, Stdio::inherit())
}

fn gateway_with_stderr(config: Value, extra: &[&str], stderr: Stdio) -> Gateway {
    gateway_with_env(config, extra, stderr, &[])
}

fn gateway_with_env(
    config: Value,
    extra: &[&str],
    stderr: Stdio,
    env: &[(&str, &Path)],
) -> Gateway {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("config.json");
    write_config(&path, &config);
    let (port, mport) = (free_port(), free_port());
    let child = Command::new(env!("CARGO_BIN_EXE_fuseone-gw"))
        .args([
            "--config",
            path.to_str().unwrap(),
            "--listen",
            &format!("127.0.0.1:{port}"),
            "--metrics-listen",
            &format!("127.0.0.1:{mport}"),
            "--reload-interval-ms",
            "100",
        ])
        .args(extra)
        .envs(env.iter().copied())
        .stdout(Stdio::null())
        .stderr(stderr)
        .spawn()
        .unwrap();
    let deadline = Instant::now() + Duration::from_secs(10);
    while !answers_http(port) || !answers_http(mport) {
        assert!(Instant::now() < deadline, "gateway did not start");
        thread::sleep(Duration::from_millis(50));
    }
    Gateway {
        child,
        base: format!("http://127.0.0.1:{port}"),
        metrics: format!("http://127.0.0.1:{mport}/metrics"),
        config: path,
        _dir: dir,
    }
}

fn client() -> reqwest::blocking::Client {
    reqwest::blocking::Client::builder()
        .timeout(Duration::from_secs(5))
        .build()
        .unwrap()
}

fn base_config(upstream: u16) -> Value {
    let up = json!({"nodes": {format!("127.0.0.1:{upstream}"): 1}});
    json!({
        "routes": [
            {"id": "open", "uri": "/get", "upstream": up},
            {"id": "secure", "uri": "/secure/*", "upstream_id": "u1",
             "plugins": {"key-auth": {}}},
            {"id": "limited", "uri": "/limited", "upstream_id": "u1",
             "plugins": {"limit-count": {"count": 2, "time_window": 60, "rejected_code": 429}}},
            {"id": "rewrite", "uri": "/old/*", "upstream_id": "u1",
             "plugins": {"proxy-rewrite": {"regex_uri": ["^/old/(.*)", "/new/$1"],
                                           "headers": {"set": {"X-Env": "demo"}}}}},
            {"id": "unsupported", "uri": "/unsupported", "upstream_id": "u1",
             "plugins": {"wolf-rbac": {}}}
        ],
        "upstreams": [{"id": "u1", "nodes": {format!("127.0.0.1:{upstream}"): 1}}],
        "consumers": [{"username": "alice", "plugins": {"key-auth": {"key": "alice-key"}}}]
    })
}

#[test]
fn proxies_to_the_upstream_with_forwarding_headers() {
    let gw = start_gateway(base_config(start_echo_upstream()));
    let resp = client()
        .get(format!("{}/get?x=1", gw.base))
        .header("host", "api.example.com")
        .send()
        .unwrap();
    assert_eq!(resp.status(), 200);
    assert_eq!(resp.headers().get("server").unwrap(), "fuseone-gw");
    let echo: Value = resp.json().unwrap();
    assert_eq!(echo["path"], "/get?x=1");
    assert_eq!(
        echo["headers"]["host"], "api.example.com",
        "pass_host defaults to pass"
    );
    assert_eq!(echo["headers"]["x-forwarded-for"], "127.0.0.1");
    assert_eq!(echo["headers"]["x-forwarded-proto"], "http");
}

/// As APISIX 3.21 (no trusted addresses): X-Forwarded-Proto, -Host and
/// -Port are set before any plugin runs, replacing what the client sent.
/// The host keeps the Host header's port; the port is that one, or the
/// listener's.
#[test]
fn forwarding_headers_replace_the_clients() {
    let gw = start_gateway(base_config(start_echo_upstream()));
    let listener_port = gw.base.rsplit(':').next().unwrap().to_string();
    let send = |host: &str| -> Value {
        client()
            .get(format!("{}/get", gw.base))
            .header("host", host)
            .header("x-forwarded-proto", "https")
            .header("x-forwarded-host", "evil.example")
            .header("x-forwarded-port", "1")
            .send()
            .unwrap()
            .json()
            .unwrap()
    };
    let echo = send("API.example.com:8443");
    assert_eq!(echo["headers"]["x-forwarded-proto"], "http");
    assert_eq!(echo["headers"]["x-forwarded-host"], "API.example.com:8443");
    assert_eq!(echo["headers"]["x-forwarded-port"], "8443");
    let echo = send("api.example.com");
    assert_eq!(echo["headers"]["x-forwarded-host"], "api.example.com");
    assert_eq!(echo["headers"]["x-forwarded-port"], listener_port.as_str());
}

#[test]
fn unknown_route_answers_404() {
    let gw = start_gateway(base_config(start_echo_upstream()));
    let resp = client().get(format!("{}/nope", gw.base)).send().unwrap();
    assert_eq!(resp.status(), 404);
    let body: Value = resp.json().unwrap();
    assert_eq!(body["error_msg"], "404 Route Not Found");
}

#[test]
fn key_auth_rejects_and_identifies_consumers() {
    let gw = start_gateway(base_config(start_echo_upstream()));
    let c = client();
    assert_eq!(
        c.get(format!("{}/secure/x", gw.base))
            .send()
            .unwrap()
            .status(),
        401
    );
    assert_eq!(
        c.get(format!("{}/secure/x", gw.base))
            .header("apikey", "bad")
            .send()
            .unwrap()
            .status(),
        401
    );
    let resp = c
        .get(format!("{}/secure/x", gw.base))
        .header("apikey", "alice-key")
        .send()
        .unwrap();
    assert_eq!(resp.status(), 200);
    let echo: Value = resp.json().unwrap();
    assert_eq!(echo["headers"]["x-consumer-username"], "alice");
}

#[test]
fn limit_count_rejects_over_the_quota() {
    let gw = start_gateway(base_config(start_echo_upstream()));
    let c = client();
    for remaining in ["1", "0"] {
        let r = c.get(format!("{}/limited", gw.base)).send().unwrap();
        assert_eq!(r.status(), 200);
        assert_eq!(r.headers().get("x-ratelimit-remaining").unwrap(), remaining);
    }
    assert_eq!(
        c.get(format!("{}/limited", gw.base))
            .send()
            .unwrap()
            .status(),
        429
    );
}

#[test]
fn proxy_rewrite_changes_path_and_headers() {
    let gw = start_gateway(base_config(start_echo_upstream()));
    let echo: Value = client()
        .get(format!("{}/old/users?id=7", gw.base))
        .send()
        .unwrap()
        .json()
        .unwrap();
    assert_eq!(echo["path"], "/new/users?id=7");
    assert_eq!(echo["headers"]["x-env"], "demo");
}

#[test]
fn route_with_unsupported_plugin_fails_closed() {
    let gw = start_gateway(base_config(start_echo_upstream()));
    assert_eq!(
        client()
            .get(format!("{}/unsupported", gw.base))
            .send()
            .unwrap()
            .status(),
        503
    );
}

#[test]
fn reloads_configuration_without_restart() {
    let upstream = start_echo_upstream();
    let gw = start_gateway(base_config(upstream));
    let c = client();
    assert_eq!(
        c.get(format!("{}/added", gw.base)).send().unwrap().status(),
        404
    );

    let mut cfg = base_config(upstream);
    cfg["routes"]
        .as_array_mut()
        .unwrap()
        .push(json!({"id": "added", "uri": "/added", "upstream_id": "u1"}));
    write_config(&gw.config, &cfg);

    let deadline = Instant::now() + Duration::from_secs(5);
    loop {
        if c.get(format!("{}/added", gw.base)).send().unwrap().status() == 200 {
            break;
        }
        assert!(Instant::now() < deadline, "new route was not picked up");
        thread::sleep(Duration::from_millis(100));
    }
    let metrics = c.get(&gw.metrics).send().unwrap().text().unwrap();
    assert!(
        metrics.contains("fuseone_gw_config_revision 2"),
        "{metrics}"
    );
}

#[test]
fn exposes_request_metrics() {
    let gw = start_gateway(base_config(start_echo_upstream()));
    let c = client();
    c.get(format!("{}/get", gw.base)).send().unwrap();
    // Counted in the log phase, after the response went out: wait for it.
    let want = r#"fuseone_gw_requests_total{route="open",status="200"} 1"#;
    let deadline = Instant::now() + Duration::from_secs(5);
    let metrics = loop {
        let metrics = c.get(&gw.metrics).send().unwrap().text().unwrap();
        if metrics.contains(want) || Instant::now() > deadline {
            break metrics;
        }
        thread::sleep(Duration::from_millis(20));
    };
    assert!(metrics.contains(want), "{metrics}");
}

/// The sample of `family` whose labels are all of `labels` (in any order),
/// as its value.
fn sample(metrics: &str, family: &str, labels: &[(&str, &str)]) -> Option<f64> {
    metrics.lines().find_map(|line| {
        let rest = line.strip_prefix(family)?.strip_prefix('{')?;
        let (set, value) = rest.split_once("} ")?;
        let all = labels
            .iter()
            .all(|(k, v)| set.split(',').any(|kv| kv == format!("{k}=\"{v}\"")));
        all.then(|| value.trim().parse().ok()).flatten()
    })
}

fn http_metrics_config(upstream: u16) -> Value {
    json!({
        "services": [{"id": "s1", "upstream": {"nodes": {format!("127.0.0.1:{upstream}"): 1}}}],
        "routes": [{"id": "keyed", "uri": "/get", "service_id": "s1", "plugins": {"key-auth": {}}}],
        "consumers": [{"username": "alice", "plugins": {"key-auth": {"key": "alice-key"}}}]
    })
}

/// Waits for the request the gateway counts in its log phase.
fn metrics_once(gw: &Gateway, family: &str, labels: &[(&str, &str)]) -> String {
    let c = client();
    let deadline = Instant::now() + Duration::from_secs(5);
    loop {
        let metrics = c.get(&gw.metrics).send().unwrap().text().unwrap();
        if sample(&metrics, family, labels).is_some() || Instant::now() > deadline {
            return metrics;
        }
        thread::sleep(Duration::from_millis(20));
    }
}

#[test]
fn http_metrics_carry_the_route_service_consumer_and_node() {
    let gw = start_gateway(http_metrics_config(start_echo_upstream()));
    let c = client();
    let r = c
        .get(format!("{}/get", gw.base))
        .header("apikey", "alice-key")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let who = [
        ("route", "keyed"),
        ("service", "s1"),
        ("consumer", "alice"),
        ("node", "127.0.0.1"),
    ];
    let mut status = who.to_vec();
    status.push(("code", "200"));
    let metrics = metrics_once(&gw, "fuseone_gw_http_status_total", &status);
    assert_eq!(
        sample(&metrics, "fuseone_gw_http_status_total", &status),
        Some(1.0),
        "{metrics}"
    );
    for kind in ["ingress", "egress"] {
        let mut l = who.to_vec();
        l.push(("type", kind));
        let bytes = sample(&metrics, "fuseone_gw_bandwidth_bytes_total", &l);
        assert!(bytes.is_some_and(|b| b > 0.0), "{kind}: {metrics}");
    }
    for kind in ["request", "upstream", "gateway"] {
        let mut l = who.to_vec();
        l.push(("type", kind));
        assert_eq!(
            sample(&metrics, "fuseone_gw_http_latency_seconds_count", &l),
            Some(1.0),
            "{kind}: {metrics}"
        );
    }
    // the buckets are APISIX's (1 ms to 60 s), in seconds
    let mut l = who.to_vec();
    l.extend([("type", "request"), ("le", "0.001")]);
    assert!(
        sample(&metrics, "fuseone_gw_http_latency_seconds_bucket", &l).is_some(),
        "{metrics}"
    );
    l.pop();
    l.push(("le", "60"));
    assert!(
        sample(&metrics, "fuseone_gw_http_latency_seconds_bucket", &l).is_some(),
        "{metrics}"
    );
    // the families from before stay
    assert!(
        metrics.contains(r#"fuseone_gw_requests_total{route="keyed",status="200"} 1"#),
        "{metrics}"
    );
}

#[test]
fn the_consumer_label_can_be_left_out() {
    let gw = start_gateway_with(
        http_metrics_config(start_echo_upstream()),
        &["--metrics-consumer-label", "false"],
    );
    client()
        .get(format!("{}/get", gw.base))
        .header("apikey", "alice-key")
        .send()
        .unwrap();
    let labels = [("route", "keyed"), ("code", "200"), ("consumer", "")];
    let metrics = metrics_once(&gw, "fuseone_gw_http_status_total", &labels);
    assert_eq!(
        sample(&metrics, "fuseone_gw_http_status_total", &labels),
        Some(1.0),
        "{metrics}"
    );
    assert!(!metrics.contains(r#"consumer="alice""#), "{metrics}");
}

#[test]
fn resolves_upstream_node_names() {
    let upstream = start_echo_upstream();
    let gw = start_gateway(json!({
        "routes": [
            {"id": "named", "uri": "/named", "upstream": {
                "nodes": {format!("localhost:{upstream}"): 1}, "pass_host": "node"}},
            {"id": "dead", "uri": "/dead", "upstream": {
                "nodes": {"no-such-host.invalid:80": 1}}}
        ]
    }));
    for _ in 0..3 {
        let resp = client().get(format!("{}/named", gw.base)).send().unwrap();
        assert_eq!(resp.status(), 200);
        let echo: Value = resp.json().unwrap();
        assert_eq!(echo["headers"]["host"], format!("localhost:{upstream}"));
    }
    let resp = client().get(format!("{}/dead", gw.base)).send().unwrap();
    assert_eq!(resp.status(), 503, "unresolvable upstream");
}

#[test]
fn serves_with_work_stealing_enabled() {
    let gw = start_gateway_with(
        base_config(start_echo_upstream()),
        &["--work-stealing", "true", "--threads", "2"],
    );
    for _ in 0..20 {
        let resp = client().get(format!("{}/get", gw.base)).send().unwrap();
        assert_eq!(resp.status(), 200);
    }
}

fn auth_config(upstream: u16) -> Value {
    let up = json!({"nodes": {format!("127.0.0.1:{upstream}"): 1}});
    json!({
        "routes": [
            {"id": "basic", "uri": "/basic", "upstream": up,
             "plugins": {"basic-auth": {"hide_credentials": true}}},
            {"id": "jwt", "uri": "/jwt", "upstream": up,
             "plugins": {"jwt-auth": {"hide_credentials": true}}},
            {"id": "staff", "uri": "/staff", "upstream": up,
             "plugins": {"key-auth": {}, "consumer-restriction": {"whitelist": ["ann"]}}},
            {"id": "group", "uri": "/group", "upstream": up, "plugins": {"key-auth": {}}}
        ],
        "global_rules": [{"id": "g", "plugins": {
            "proxy-rewrite": {"headers": {"set": {"x-global": "yes"}}}}}],
        "consumer_groups": [{"id": "trial", "plugins": {
            "limit-count": {"count": 1, "time_window": 60, "rejected_code": 429,
                            "key": "consumer_name"}}}],
        "consumers": [
            {"username": "ann", "labels": {"custom_id": "emp-7"}, "plugins": {
                "key-auth": {"key": "ann-key"},
                "basic-auth": {"username": "ann", "password": "s3cret"},
                "jwt-auth": {"key": "ann-jwt", "secret": "jwt-secret"}}},
            {"username": "bob", "group_id": "trial", "plugins": {"key-auth": {"key": "bob-key"}}}
        ]
    })
}

#[test]
fn basic_auth_end_to_end() {
    let gw = start_gateway(auth_config(start_echo_upstream()));
    let resp = client().get(format!("{}/basic", gw.base)).send().unwrap();
    assert_eq!(resp.status(), 401);
    assert_eq!(
        resp.headers().get("www-authenticate").unwrap(),
        "Basic realm=\"basic\""
    );
    let resp = client()
        .get(format!("{}/basic", gw.base))
        .basic_auth("ann", Some("s3cret"))
        .send()
        .unwrap();
    assert_eq!(resp.status(), 200);
    let echo: Value = resp.json().unwrap();
    assert_eq!(echo["headers"]["x-consumer-username"], "ann");
    assert_eq!(echo["headers"]["x-consumer-custom-id"], "emp-7");
    assert_eq!(echo["headers"]["x-global"], "yes", "global rule ran");
    assert!(echo["headers"].get("authorization").is_none(), "hidden");
}

#[test]
fn jwt_auth_end_to_end_hides_query_token() {
    let gw = start_gateway(auth_config(start_echo_upstream()));
    let token = jsonwebtoken::encode(
        &jsonwebtoken::Header::default(),
        &json!({"key": "ann-jwt"}),
        &jsonwebtoken::EncodingKey::from_secret(b"jwt-secret"),
    )
    .unwrap();
    let resp = client()
        .get(format!("{}/jwt?a=1&jwt={token}&b=2", gw.base))
        .send()
        .unwrap();
    assert_eq!(resp.status(), 200);
    let echo: Value = resp.json().unwrap();
    assert_eq!(echo["path"], "/jwt?a=1&b=2");
    assert_eq!(echo["headers"]["x-consumer-username"], "ann");

    let resp = client()
        .get(format!("{}/jwt", gw.base))
        .bearer_auth("not.a.jwt")
        .send()
        .unwrap();
    assert_eq!(resp.status(), 401);
    assert_eq!(
        resp.text().unwrap(),
        r#"{"message":"JWT token invalid"}"#.to_owned() + "\n"
    );
}

#[test]
fn consumer_restriction_and_consumer_group_limits() {
    let gw = start_gateway(auth_config(start_echo_upstream()));
    let get = |path: &str, key: &str| {
        client()
            .get(format!("{}{path}", gw.base))
            .header("apikey", key)
            .send()
            .unwrap()
            .status()
    };
    assert_eq!(get("/staff", "ann-key"), 200);
    assert_eq!(get("/staff", "bob-key"), 403);
    // bob's group allows one request a minute
    assert_eq!(get("/group", "bob-key"), 200);
    assert_eq!(get("/group", "bob-key"), 429);
    assert_eq!(get("/group", "ann-key"), 200, "ann is not in the group");
}

#[test]
fn spoofed_consumer_headers_are_dropped() {
    let gw = start_gateway(base_config(start_echo_upstream()));
    let echo: Value = client()
        .get(format!("{}/get", gw.base))
        .header("x-consumer-username", "admin")
        .header("x-consumer-custom-id", "1")
        .send()
        .unwrap()
        .json()
        .unwrap();
    assert!(echo["headers"].get("x-consumer-username").is_none());
    assert!(echo["headers"].get("x-consumer-custom-id").is_none());
}

// ---- TLS ----------------------------------------------------------------

use fuseone_gw::tls::testcert::self_signed;
use openssl::ssl::{SslConnector, SslMethod, SslVerifyMode};

struct TlsGateway {
    gw: Gateway,
    tls_port: u16,
    cert_dir: tempfile::TempDir,
}

fn write_cert(dir: &Path, file: &str, names: &[&str]) {
    let (cert, key) = self_signed(names);
    // key first: the gateway reads a pair when it sees the .crt
    std::fs::write(dir.join(format!("{file}.key")), key).unwrap();
    std::fs::write(dir.join(format!("{file}.crt")), cert).unwrap();
}

fn start_tls_gateway(extra: &[&str]) -> TlsGateway {
    let cert_dir = tempfile::tempdir().unwrap();
    write_cert(cert_dir.path(), "api", &["api.test"]);
    write_cert(cert_dir.path(), "shop", &["*.shop.test"]);
    let tls_port = free_port();
    let listen = format!("127.0.0.1:{tls_port}");
    let mut args = vec![
        "--listen-tls",
        listen.as_str(),
        "--tls-cert-dir",
        cert_dir.path().to_str().unwrap(),
    ];
    args.extend_from_slice(extra);
    let gw = start_gateway_with(base_config(start_echo_upstream()), &args);
    let deadline = Instant::now() + Duration::from_secs(10);
    while tls_get(tls_port, "api.test", "X25519", "/get").is_err() {
        assert!(Instant::now() < deadline, "TLS listener did not start");
        thread::sleep(Duration::from_millis(50));
    }
    TlsGateway {
        gw,
        tls_port,
        cert_dir,
    }
}

struct TlsResponse {
    status: u16,
    body: String,
    /// CN of the certificate the gateway presented
    cert_cn: String,
    /// key exchange group negotiated
    group: String,
}

fn negotiated_group(ssl: &openssl::ssl::SslRef) -> String {
    use foreign_types::ForeignTypeRef;
    let name = unsafe { openssl_sys::SSL_get0_group_name(ssl.as_ptr()) };
    if name.is_null() {
        return String::new();
    }
    unsafe { std::ffi::CStr::from_ptr(name) }
        .to_string_lossy()
        .into_owned()
}

/// GET `path` over TLS with `sni`, offering only `groups`.
fn tls_get(port: u16, sni: &str, groups: &str, path: &str) -> Result<TlsResponse, String> {
    let mut b = SslConnector::builder(SslMethod::tls()).unwrap();
    b.set_verify(SslVerifyMode::NONE);
    b.set_groups_list(groups).unwrap();
    let connector = b.build();
    let tcp = TcpStream::connect(("127.0.0.1", port)).map_err(|e| e.to_string())?;
    tcp.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
    let mut cfg = connector.configure().unwrap();
    cfg.set_verify_hostname(false);
    let mut tls = cfg.connect(sni, tcp).map_err(|e| e.to_string())?;
    let cert_cn = tls
        .ssl()
        .peer_certificate()
        .and_then(|c| {
            c.subject_name()
                .entries()
                .next()
                .and_then(|e| e.data().to_string().ok())
        })
        .unwrap_or_default();
    let group = negotiated_group(tls.ssl());
    write!(
        tls,
        "GET {path} HTTP/1.1\r\nHost: {sni}\r\nConnection: close\r\n\r\n"
    )
    .map_err(|e| e.to_string())?;
    let mut raw = String::new();
    let _ = tls.read_to_string(&mut raw);
    let status = raw
        .split_whitespace()
        .nth(1)
        .and_then(|s| s.parse().ok())
        .unwrap_or(0);
    let body = raw.split("\r\n\r\n").nth(1).unwrap_or_default().to_string();
    Ok(TlsResponse {
        status,
        body,
        cert_cn,
        group,
    })
}

#[test]
fn tls_picks_the_certificate_by_sni_and_forwards_https() {
    let t = start_tls_gateway(&[]);
    let r = tls_get(t.tls_port, "api.test", "X25519", "/get").unwrap();
    assert_eq!(r.status, 200);
    assert_eq!(r.cert_cn, "api.test");
    let echo: Value = serde_json::from_str(&r.body).unwrap();
    assert_eq!(echo["headers"]["x-forwarded-proto"], "https");

    let r = tls_get(t.tls_port, "cart.shop.test", "X25519", "/get").unwrap();
    assert_eq!(r.cert_cn, "*.shop.test");

    assert!(
        tls_get(t.tls_port, "unknown.test", "X25519", "/get").is_err(),
        "no certificate for this SNI"
    );
}

#[test]
fn tls_negotiates_post_quantum_key_exchange() {
    let t = start_tls_gateway(&[]);
    // a client that offers only the hybrid ML-KEM group
    let r = tls_get(t.tls_port, "api.test", "X25519MLKEM768", "/get").unwrap();
    assert_eq!(r.status, 200);
    assert_eq!(r.group, "X25519MLKEM768");
    // a classical client still works (OpenSSL names this group in lowercase)
    let r = tls_get(t.tls_port, "api.test", "X25519:P-256", "/get").unwrap();
    assert_eq!(r.group, "x25519");
    // a client offering both gets the post-quantum one
    let r = tls_get(t.tls_port, "api.test", "X25519:X25519MLKEM768", "/get").unwrap();
    assert_eq!(r.group, "X25519MLKEM768");

    let metrics = client().get(&t.gw.metrics).send().unwrap().text().unwrap();
    let pq = metrics
        .lines()
        .find(|l| l.starts_with("fuseone_gw_tls_handshakes_total") && l.contains("X25519MLKEM768"))
        .unwrap_or_default();
    assert!(pq.ends_with(" 2"), "two PQ handshakes: {pq}");
}

// ---- mTLS ---------------------------------------------------------------

use fuseone_gw::tls::testcert;

type Pair = (String, String);

struct MtlsGateway {
    _gw: Gateway,
    port: u16,
    ca: Pair,
}

/// HTTPS on `mtls.test` (certificate required), `open.mtls.test` (required
/// but for `/public/`), `deep.mtls.test` (depth 0) and `api.test` (none).
fn start_mtls_gateway() -> MtlsGateway {
    let ca = testcert::ca("Test CA");
    let up = start_echo_upstream();
    let mut config = base_config(up);
    let server = |sni: &str, client: Value| {
        let (cert, key) = self_signed(&[sni]);
        let mut s = json!({"id": sni, "snis": [sni], "cert": cert, "key": key});
        if !client.is_null() {
            s["client"] = client;
        }
        s
    };
    config["ssls"] = json!([
        server("mtls.test", json!({"ca": ca.0})),
        server(
            "open.mtls.test",
            json!({"ca": ca.0, "skip_mtls_uri_regex": ["^/public/"]})
        ),
        server("deep.mtls.test", json!({"ca": ca.0, "depth": 0})),
        server("api.test", Value::Null),
    ]);
    let headers = json!({"set": {
        "X-Client-DN": "$ssl_client_s_dn",
        "X-Client-Verify": "$ssl_client_verify",
        "X-Client-Serial": "$ssl_client_serial",
        "X-SNI": "$ssl_server_name"
    }});
    let routes = config["routes"].as_array_mut().unwrap();
    routes.push(json!({"id": "who", "uri": "/who", "upstream_id": "u1",
                       "plugins": {"response-rewrite": {"headers": headers}}}));
    routes.push(
        json!({"id": "named", "uri": "/public/named", "upstream_id": "u1",
        "plugins": {
            "client-cert": {"allowed_cn": ["alice"], "rejected_code": 403},
            "response-rewrite": {"headers": {"set": {"X-CN": "$ctx_client_cert_cn"}}}
        }}),
    );
    routes.push(json!({"id": "public", "uri": "/public/*", "upstream_id": "u1"}));
    let port = free_port();
    let listen = format!("127.0.0.1:{port}");
    let gw = start_gateway_with(config, &["--listen-tls", listen.as_str()]);
    let deadline = Instant::now() + Duration::from_secs(10);
    while mtls_get(port, "api.test", "api.test", "/get", None).is_err() {
        assert!(Instant::now() < deadline, "TLS listener did not start");
        thread::sleep(Duration::from_millis(50));
    }
    MtlsGateway { _gw: gw, port, ca }
}

/// GET `path` with `host`, over TLS to `sni`, with a client certificate
/// (key, certificate and the chain after it) or none. The status (0 when
/// the gateway closed the connection without an answer) and the whole answer.
fn mtls_get(
    port: u16,
    sni: &str,
    host: &str,
    path: &str,
    client: Option<(&Pair, &[&str])>,
) -> Result<(u16, String), String> {
    let mut b = SslConnector::builder(SslMethod::tls()).unwrap();
    b.set_verify(SslVerifyMode::NONE);
    if let Some(((cert, key), chain)) = client {
        b.set_certificate(&openssl::x509::X509::from_pem(cert.as_bytes()).unwrap())
            .unwrap();
        b.set_private_key(&openssl::pkey::PKey::private_key_from_pem(key.as_bytes()).unwrap())
            .unwrap();
        for c in chain {
            b.add_extra_chain_cert(openssl::x509::X509::from_pem(c.as_bytes()).unwrap())
                .unwrap();
        }
    }
    let connector = b.build();
    let tcp = TcpStream::connect(("127.0.0.1", port)).map_err(|e| e.to_string())?;
    tcp.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
    let mut cfg = connector.configure().unwrap();
    cfg.set_verify_hostname(false);
    let mut tls = cfg.connect(sni, tcp).map_err(|e| e.to_string())?;
    let request = format!("GET {path} HTTP/1.1\r\nHost: {host}\r\nConnection: close\r\n\r\n");
    if tls.write_all(request.as_bytes()).is_err() {
        return Ok((0, String::new()));
    }
    let mut raw = Vec::new();
    let _ = tls.read_to_end(&mut raw);
    let raw = String::from_utf8_lossy(&raw);
    let status = raw
        .split_whitespace()
        .nth(1)
        .and_then(|s| s.parse().ok())
        .unwrap_or(0);
    Ok((status, raw.into_owned()))
}

fn tls_status(r: Result<(u16, String), String>) -> u16 {
    r.map_or(0, |(s, _)| s)
}

#[test]
fn mtls_requires_a_certificate_of_the_ca_in_the_handshake() {
    let t = start_mtls_gateway();
    let alice = testcert::client("alice", &t.ca, 30, 0x2a);
    let (code, raw) = mtls_get(
        t.port,
        "mtls.test",
        "mtls.test",
        "/who",
        Some((&alice, &[])),
    )
    .unwrap();
    assert_eq!(code, 200, "{raw}");
    let raw = raw.to_ascii_lowercase();
    for line in [
        "x-client-dn: cn=alice,o=fuseone test,c=br\r\n",
        "x-client-verify: success\r\n",
        "x-client-serial: 2a\r\n",
        "x-sni: mtls.test\r\n",
    ] {
        assert!(raw.contains(line), "{line:?} in {raw}");
    }

    // no certificate, another CA's, an expired one: no answer
    let other = testcert::ca("Other CA");
    let mallory = testcert::client("mallory", &other, 30, 3);
    let expired = testcert::client("alice", &t.ca, -2, 4);
    for client in [None, Some((&mallory, &[][..])), Some((&expired, &[][..]))] {
        let r = mtls_get(t.port, "mtls.test", "mtls.test", "/who", client);
        assert_eq!(tls_status(r), 0, "refused in the handshake");
    }
    // an entry without the check answers without a certificate
    assert_eq!(
        tls_status(mtls_get(t.port, "api.test", "api.test", "/get", None)),
        200
    );
}

#[test]
fn mtls_skip_uri_regex_lets_some_paths_through() {
    let t = start_mtls_gateway();
    let get = |path: &str, client| {
        tls_status(mtls_get(
            t.port,
            "open.mtls.test",
            "open.mtls.test",
            path,
            client,
        ))
    };
    assert_eq!(get("/public/a", None), 200);
    assert_eq!(get("/get", None), 400, "no certificate");
    // an encoded slash is still checked against the pattern
    assert_eq!(get("/public%2Fa", None), 400);
    let other = testcert::ca("Other CA");
    let mallory = testcert::client("mallory", &other, 30, 3);
    assert_eq!(get("/get", Some((&mallory, &[]))), 400, "not of the CA");
    let alice = testcert::client("alice", &t.ca, 30, 5);
    assert_eq!(get("/get", Some((&alice, &[]))), 200);
    let (_, body) = mtls_get(
        t.port,
        "open.mtls.test",
        "open.mtls.test",
        "/who",
        Some((&mallory, &[])),
    )
    .unwrap();
    assert!(body.contains("400"), "{body}");
}

#[test]
fn client_cert_plugin_checks_the_handshake_certificate_per_route() {
    let t = start_mtls_gateway();
    // the entry lets /public/ through without a certificate; the route wants one
    let get = |client| {
        mtls_get(
            t.port,
            "open.mtls.test",
            "open.mtls.test",
            "/public/named",
            client,
        )
    };
    assert_eq!(tls_status(get(None)), 403);
    let bob = testcert::client("bob", &t.ca, 30, 10);
    assert_eq!(tls_status(get(Some((&bob, &[])))), 403, "not an allowed CN");
    let other = testcert::client("alice", &testcert::ca("Other CA"), 30, 11);
    assert_eq!(
        tls_status(get(Some((&other, &[])))),
        403,
        "unverified in the handshake"
    );
    let alice = testcert::client("alice", &t.ca, 30, 12);
    let (code, raw) = get(Some((&alice, &[]))).unwrap();
    assert_eq!(code, 200);
    assert!(
        raw.to_ascii_lowercase().contains("x-cn: alice\r\n"),
        "{raw}"
    );
    let metrics = client().get(&t._gw.metrics).send().unwrap().text().unwrap();
    for outcome in ["ok", "missing", "blocked", "untrusted"] {
        let line =
            format!("fuseone_gw_client_cert_total{{outcome=\"{outcome}\",route=\"named\"}} 1");
        assert!(metrics.contains(&line), "{line}");
    }
}

#[test]
fn mtls_host_must_be_the_server_name_of_the_handshake() {
    let t = start_mtls_gateway();
    // a connection made for an entry without the check cannot reach one with it
    assert_eq!(
        tls_status(mtls_get(t.port, "api.test", "mtls.test", "/get", None)),
        421
    );
    let alice = testcert::client("alice", &t.ca, 30, 6);
    let r = mtls_get(
        t.port,
        "open.mtls.test",
        "mtls.test:443",
        "/public/a",
        Some((&alice, &[])),
    );
    assert_eq!(tls_status(r), 421, "another entry's verified certificate");
    let r = mtls_get(
        t.port,
        "mtls.test",
        "MTLS.test",
        "/get",
        Some((&alice, &[])),
    );
    assert_eq!(tls_status(r), 200, "the host is compared as a server name");
}

/// GET `/get` over TLS to `sni` with `client`, resuming `session`: the
/// status, whether the session was resumed, and the session to resume later.
fn mtls_resume(
    port: u16,
    sni: &str,
    client: Option<&Pair>,
    session: Option<&openssl::ssl::SslSession>,
) -> (u16, bool, Option<openssl::ssl::SslSession>) {
    let mut b = SslConnector::builder(SslMethod::tls()).unwrap();
    b.set_verify(SslVerifyMode::NONE);
    if let Some((cert, key)) = client {
        b.set_certificate(&openssl::x509::X509::from_pem(cert.as_bytes()).unwrap())
            .unwrap();
        b.set_private_key(&openssl::pkey::PKey::private_key_from_pem(key.as_bytes()).unwrap())
            .unwrap();
    }
    let connector = b.build();
    let tcp = TcpStream::connect(("127.0.0.1", port)).unwrap();
    tcp.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
    let mut cfg = connector.configure().unwrap();
    cfg.set_verify_hostname(false);
    if let Some(s) = session {
        // SAFETY: the session comes from a connection to the same server
        unsafe { cfg.set_session(s).unwrap() };
    }
    let Ok(mut tls) = cfg.connect(sni, tcp) else {
        return (0, false, None);
    };
    let request = format!("GET /get HTTP/1.1\r\nHost: {sni}\r\nConnection: close\r\n\r\n");
    let _ = tls.write_all(request.as_bytes());
    let mut raw = Vec::new();
    let _ = tls.read_to_end(&mut raw);
    let raw = String::from_utf8_lossy(&raw);
    let status = raw
        .split_whitespace()
        .nth(1)
        .and_then(|s| s.parse().ok())
        .unwrap_or(0);
    let reused = tls.ssl().session_reused();
    (status, reused, tls.ssl().session().map(|s| s.to_owned()))
}

/// The listener resumes no sessions today; should it, a session of another
/// server name must not carry its check over (APISIX's session hostname check).
#[test]
fn mtls_session_of_another_server_name_is_not_trusted() {
    let t = start_mtls_gateway();
    let alice = testcert::client("alice", &t.ca, 30, 9);
    // a session of an entry without the check, offered to one with it
    let (code, _, plain) = mtls_resume(t.port, "api.test", None, None);
    assert_eq!(code, 200);
    let (code, reused, _) = mtls_resume(t.port, "mtls.test", None, Some(&plain.unwrap()));
    assert_ne!(code, 200, "resumed: {reused}");
    // a verified session of another entry with the same CA
    let (code, _, open) = mtls_resume(t.port, "open.mtls.test", Some(&alice), None);
    assert_eq!(code, 200);
    let (code, reused, _) = mtls_resume(t.port, "mtls.test", None, Some(&open.unwrap()));
    assert_ne!(code, 200, "resumed: {reused}");
}

#[test]
fn mtls_depth_bounds_the_intermediates() {
    let t = start_mtls_gateway();
    let inter = testcert::intermediate("Issuing CA", &t.ca);
    let bob = testcert::client("bob", &inter, 30, 7);
    let chain = [inter.0.as_str()];
    let r = mtls_get(
        t.port,
        "mtls.test",
        "mtls.test",
        "/who",
        Some((&bob, &chain)),
    );
    assert_eq!(tls_status(r), 200, "depth 1: one intermediate");
    let r = mtls_get(
        t.port,
        "deep.mtls.test",
        "deep.mtls.test",
        "/get",
        Some((&bob, &chain)),
    );
    assert_eq!(tls_status(r), 0, "depth 0: none");
    let alice = testcert::client("alice", &t.ca, 30, 8);
    let r = mtls_get(
        t.port,
        "deep.mtls.test",
        "deep.mtls.test",
        "/get",
        Some((&alice, &[])),
    );
    assert_eq!(tls_status(r), 200);
}

#[test]
fn tls_groups_option_controls_key_exchange() {
    let t = start_tls_gateway(&["--tls-groups", "X25519"]);
    assert!(tls_get(t.tls_port, "api.test", "X25519MLKEM768", "/get").is_err());
    assert_eq!(
        tls_get(t.tls_port, "api.test", "X25519", "/get")
            .unwrap()
            .status,
        200
    );
}

#[test]
fn tls_picks_up_new_certificates_without_restart() {
    let t = start_tls_gateway(&[]);
    assert!(tls_get(t.tls_port, "new.test", "X25519", "/get").is_err());
    write_cert(t.cert_dir.path(), "new", &["new.test"]);
    let deadline = Instant::now() + Duration::from_secs(5);
    loop {
        if let Ok(r) = tls_get(t.tls_port, "new.test", "X25519", "/get") {
            assert_eq!(r.cert_cn, "new.test");
            break;
        }
        assert!(Instant::now() < deadline, "new certificate not served");
        thread::sleep(Duration::from_millis(100));
    }
}

/// HTTPS upstream that accepts only `groups` and answers with the key
/// exchange group it negotiated.
fn start_tls_upstream(groups: &str) -> u16 {
    use openssl::ssl::SslAcceptor;
    let (cert, key) = self_signed(&["backend.test"]);
    let mut b = SslAcceptor::mozilla_intermediate_v5(SslMethod::tls()).unwrap();
    b.set_certificate(&openssl::x509::X509::from_pem(cert.as_bytes()).unwrap())
        .unwrap();
    b.set_private_key(&openssl::pkey::PKey::private_key_from_pem(key.as_bytes()).unwrap())
        .unwrap();
    b.set_groups_list(groups).unwrap();
    let acceptor = std::sync::Arc::new(b.build());
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    thread::spawn(move || {
        for stream in listener.incoming().flatten() {
            let acceptor = acceptor.clone();
            thread::spawn(move || {
                let Ok(mut tls) = acceptor.accept(stream) else {
                    return;
                };
                let mut head = Vec::new();
                let mut byte = [0u8; 1];
                while !head.ends_with(b"\r\n\r\n") && tls.read_exact(&mut byte).is_ok() {
                    head.push(byte[0]);
                }
                let body = json!({"group": negotiated_group(tls.ssl())}).to_string();
                let _ = write!(
                    tls,
                    "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                    body.len()
                );
            });
        }
    });
    port
}

#[test]
fn upstream_tls_uses_post_quantum_key_exchange() {
    let backend = start_tls_upstream("X25519MLKEM768");
    let up = |verify: Option<bool>| {
        let mut u = json!({"scheme": "https", "nodes": {format!("127.0.0.1:{backend}"): 1}});
        if let Some(v) = verify {
            u["tls"] = json!({"verify": v});
        }
        u
    };
    let gw = start_gateway(json!({"routes": [
        {"id": "pq", "uri": "/pq", "upstream": up(Some(false))},
        {"id": "verified", "uri": "/verified", "upstream": up(None)}
    ]}));
    let resp = client().get(format!("{}/pq", gw.base)).send().unwrap();
    assert_eq!(resp.status(), 200);
    let body: Value = resp.json().unwrap();
    assert_eq!(
        body["group"], "X25519MLKEM768",
        "gateway to backend is post-quantum"
    );

    // certificates are verified unless the upstream says otherwise
    let resp = client()
        .get(format!("{}/verified", gw.base))
        .send()
        .unwrap();
    assert_eq!(resp.status(), 502, "self-signed backend rejected");
}

/// HTTPS upstream on `bind` with `cert`, answering 200 on connections
/// kept alive. Returns its port, and the connections and requests it got.
fn start_https_upstream(bind: &str, cert: &(String, String)) -> (u16, Counts) {
    use openssl::ssl::SslAcceptor;
    let mut b = SslAcceptor::mozilla_intermediate_v5(SslMethod::tls()).unwrap();
    b.set_certificate(&openssl::x509::X509::from_pem(cert.0.as_bytes()).unwrap())
        .unwrap();
    b.set_private_key(&openssl::pkey::PKey::private_key_from_pem(cert.1.as_bytes()).unwrap())
        .unwrap();
    let acceptor = std::sync::Arc::new(b.build());
    let listener = TcpListener::bind(bind).unwrap();
    let port = listener.local_addr().unwrap().port();
    let counts = Counts::default();
    let count = counts.clone();
    thread::spawn(move || {
        for stream in listener.incoming().flatten() {
            let acceptor = acceptor.clone();
            let count = count.clone();
            thread::spawn(move || {
                let Ok(tls) = acceptor.accept(stream) else {
                    return;
                };
                count.0.fetch_add(1, Ordering::SeqCst);
                let mut tls = BufReader::new(tls);
                loop {
                    let mut line = String::new();
                    let mut ended = false;
                    while tls.read_line(&mut line).is_ok_and(|n| n > 0) {
                        if line == "\r\n" {
                            ended = true;
                            break;
                        }
                        line.clear();
                    }
                    let answered = ended
                        && tls
                            .get_mut()
                            .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
                            .is_ok();
                    if !answered {
                        return;
                    }
                    count.1.fetch_add(1, Ordering::SeqCst);
                }
            });
        }
    });
    (port, counts)
}

/// Connections and requests an upstream got.
#[derive(Clone, Default)]
struct Counts(std::sync::Arc<AtomicUsize>, std::sync::Arc<AtomicUsize>);

impl Counts {
    fn get(&self) -> (usize, usize) {
        (self.0.load(Ordering::SeqCst), self.1.load(Ordering::SeqCst))
    }
}

// A node given as an address is checked against the certificate's IP
// SANs, a node given by name against its DNS names, as before (#138).
#[test]
fn upstream_tls_verifies_address_nodes_against_the_ip_sans() {
    let ca = testcert::ca("upstream CA");
    let dir = tempfile::tempdir().unwrap();
    let bundle = dir.path().join("ca.pem");
    std::fs::write(&bundle, &ca.0).unwrap();
    let issued = |san: &str| testcert::server_with_san("backend", san, &ca);
    let both = issued("DNS:localhost,IP:127.0.0.1,IP:::1");
    let (v4, v4_conns) = start_https_upstream("127.0.0.1:0", &both);
    let (v6, _) = start_https_upstream("[::1]:0", &both);
    let (other_ip, other_ip_got) =
        start_https_upstream("127.0.0.1:0", &issued("DNS:localhost,IP:127.0.0.2"));
    let (ip_only, _) = start_https_upstream("127.0.0.1:0", &issued("IP:127.0.0.1"));
    // a DNS name spelling the address is not an IP SAN
    let (dns_spelling, dns_spelling_got) =
        start_https_upstream("127.0.0.1:0", &issued("DNS:127.0.0.1"));
    let unknown_ca =
        testcert::server_with_san("backend", "IP:127.0.0.1", &testcert::ca("other CA"));
    let (unknown, _) = start_https_upstream("127.0.0.1:0", &unknown_ca);
    let route = |id: &str, node: String, verify: bool| {
        json!({"id": id, "uri": format!("/{id}"), "upstream": {"scheme": "https",
            "nodes": {node: 1}, "retries": 0, "tls": {"verify": verify}}})
    };
    let gw = gateway_with_env(
        json!({"routes": [
            route("v4", format!("127.0.0.1:{v4}"), true),
            route("v6", format!("[::1]:{v6}"), true),
            route("name", format!("localhost:{v4}"), true),
            route("other-ip", format!("127.0.0.1:{other_ip}"), true),
            route("name-not-in-cert", format!("localhost:{ip_only}"), true),
            route("dns-spelling", format!("127.0.0.1:{dns_spelling}"), true),
            route("unknown-ca", format!("127.0.0.1:{unknown}"), true),
            route("unverified", format!("127.0.0.1:{unknown}"), false),
        ]}),
        &[],
        Stdio::inherit(),
        &[("SSL_CERT_FILE", &bundle)],
    );
    let status = |id: &str| {
        client()
            .get(format!("{}/{id}", gw.base))
            .send()
            .unwrap()
            .status()
            .as_u16()
    };
    for (id, want) in [
        ("v4", 200),
        ("v4", 200),
        ("v6", 200),
        ("name", 200),
        ("other-ip", 502),
        ("other-ip", 502),
        ("name-not-in-cert", 502),
        ("dns-spelling", 502),
        ("unknown-ca", 502),
        ("unverified", 200),
    ] {
        assert_eq!(status(id), want, "{id}");
    }
    // the second request to v4 went on the connection of the first
    assert_eq!(v4_conns.get(), (2, 3), "v4 and name, one connection each");
    // refused before anything was sent
    assert_eq!(other_ip_got.get(), (2, 0));
    assert_eq!(dns_spelling_got.get(), (1, 0));
}

fn wave1_config(upstream: u16) -> Value {
    let up = json!({"nodes": {format!("127.0.0.1:{upstream}"): 1}});
    json!({
        "routes": [
            {"id": "cors-auth", "uri": "/cors/*", "upstream": up,
             "plugins": {"cors": {"allow_origins": "https://app.test"}, "key-auth": {}}},
            {"id": "real-ip", "uri": "/office/*", "upstream": up,
             "plugins": {"real-ip": {"source": "http_x_forwarded_for", "trusted_addresses": ["127.0.0.0/8"]},
                         "ip-restriction": {"whitelist": ["203.0.113.0/24"]}}},
            {"id": "rid", "uri": "/rid", "upstream": up, "plugins": {"request-id": {}}},
            {"id": "beta", "uri": "/feature", "priority": 1, "upstream": up,
             "vars": [["http_x_beta", "==", "1"]],
             "plugins": {"proxy-rewrite": {"headers": {"set": {"x-variant": "beta"}}}}},
            {"id": "stable", "uri": "/feature", "upstream": up},
            {"id": "lua", "uri": "/lua", "upstream": up, "filter_func": "function() return true end"},
            {"id": "to-https", "uri": "/insecure", "upstream": up, "plugins": {"redirect": {"http_to_https": true}}},
            {"id": "mock", "uri": "/mock", "upstream": up,
             "plugins": {"mocking": {"response_example": "{\"id\":\"$arg_id\"}", "response_status": 201}}}
        ],
        "consumers": [{"username": "alice", "plugins": {"key-auth": {"key": "alice-key"}}}]
    })
}

#[test]
fn review149_cors_keeps_origin_after_rewrite_and_gzip() {
    let up = json!({"nodes":{format!("127.0.0.1:{}",start_echo_upstream()):1}});
    let cors = json!({"allow_origins_by_regex":["^https://a[.]test$"]});
    let gw = start_gateway(json!({"routes":[
        {"id":"vr","uri":"/rewritten","upstream":up,"plugins":{
            "cors":cors,"response-rewrite":{"headers":{"set":{"Vary":"Accept-Language"}}}
        }},
        {"id":"vg","uri":"/vary/gzip","upstream":up,"plugins":{
            "cors":cors,"gzip":{"types":["application/json"],"min_length":1,"vary":true}
        }}
    ]}));
    let c = client();
    for (path, want) in [
        ("/rewritten", "Accept-Language, Origin"),
        ("/vary/gzip", "Accept-Encoding, Origin"),
    ] {
        for origin in ["https://a.test", "https://b.test"] {
            let r = c
                .get(format!("{}{path}", gw.base))
                .header("origin", origin)
                .send()
                .unwrap();
            assert_eq!(r.status(), 200);
            assert_eq!(
                r.headers().get_all("vary").iter().collect::<Vec<_>>(),
                [want],
                "{path} {origin}"
            );
        }
    }
}

#[test]
fn cors_by_regex_varies_on_origin_with_the_upstream_vary() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let gw = start_gateway(json!({"routes": [
        {"id": "cors-regex", "uri": "/vary/*", "upstream": up,
         "plugins": {"cors": {"allow_origins_by_regex": ["^https://[ab][.]test$"]}}}
    ]}));
    let c = client();
    for origin in ["https://a.test", "https://b.test"] {
        let r = c
            .get(format!("{}/vary/x", gw.base))
            .header("origin", origin)
            .send()
            .unwrap();
        assert_eq!(r.status(), 200);
        assert_eq!(r.headers()["access-control-allow-origin"], origin);
        let vary: Vec<_> = r.headers().get_all("vary").iter().collect();
        assert_eq!(vary, ["Accept-Encoding, Origin"], "{origin}");
    }
    // an origin the regex refuses: no CORS headers, the same Vary
    let r = c
        .get(format!("{}/vary/x", gw.base))
        .header("origin", "https://c.test")
        .send()
        .unwrap();
    assert!(r.headers().get("access-control-allow-origin").is_none());
    assert_eq!(r.headers()["vary"], "Accept-Encoding, Origin");
}

#[test]
fn plugin_replies_carry_response_headers_like_cors() {
    let gw = start_gateway(wave1_config(start_echo_upstream()));
    let c = client();
    // key-auth rejects, but the browser still gets the CORS headers
    let r = c
        .get(format!("{}/cors/x", gw.base))
        .header("origin", "https://app.test")
        .send()
        .unwrap();
    assert_eq!(r.status(), 401);
    assert_eq!(
        r.headers()["access-control-allow-origin"],
        "https://app.test"
    );
    assert_eq!(r.headers()["vary"], "Origin");
    // preflight is answered before auth
    let r = c
        .request(reqwest::Method::OPTIONS, format!("{}/cors/x", gw.base))
        .header("origin", "https://app.test")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    assert_eq!(
        r.headers()["access-control-allow-origin"],
        "https://app.test"
    );
    // proxied responses too
    let r = c
        .get(format!("{}/cors/x", gw.base))
        .header("origin", "https://app.test")
        .header("apikey", "alice-key")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    assert_eq!(
        r.headers()["access-control-allow-origin"],
        "https://app.test"
    );
}

#[test]
fn real_ip_feeds_restrictions_and_the_upstream() {
    let gw = start_gateway(wave1_config(start_echo_upstream()));
    let c = client();
    let r = c
        .get(format!("{}/office/x", gw.base))
        .header("x-forwarded-for", "198.51.100.1, 203.0.113.9")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let echo: Value = r.json().unwrap();
    assert_eq!(echo["headers"]["x-real-ip"], "203.0.113.9");
    assert_eq!(
        echo["headers"]["x-forwarded-for"],
        "198.51.100.1, 203.0.113.9, 203.0.113.9"
    );
    let r = c
        .get(format!("{}/office/x", gw.base))
        .header("x-forwarded-for", "198.51.100.1")
        .send()
        .unwrap();
    assert_eq!(r.status(), 403);
    assert_eq!(
        r.text().unwrap(),
        "{\"message\":\"Your IP address is not allowed\"}\n"
    );
}

#[test]
fn request_id_reaches_upstream_and_response() {
    let gw = start_gateway(wave1_config(start_echo_upstream()));
    let r = client().get(format!("{}/rid", gw.base)).send().unwrap();
    let id = r.headers()["x-request-id"].to_str().unwrap().to_string();
    let echo: Value = r.json().unwrap();
    assert_eq!(echo["headers"]["x-request-id"], id.as_str());
    assert_eq!(id.len(), 36);
}

#[test]
fn route_vars_choose_the_route_and_filter_func_fails_closed() {
    let gw = start_gateway(wave1_config(start_echo_upstream()));
    let c = client();
    let beta: Value = c
        .get(format!("{}/feature", gw.base))
        .header("x-beta", "1")
        .send()
        .unwrap()
        .json()
        .unwrap();
    assert_eq!(beta["headers"]["x-variant"], "beta");
    let stable: Value = c
        .get(format!("{}/feature", gw.base))
        .send()
        .unwrap()
        .json()
        .unwrap();
    assert_eq!(stable["headers"]["x-variant"], Value::Null);
    assert_eq!(
        c.get(format!("{}/lua", gw.base)).send().unwrap().status(),
        503
    );
}

#[test]
fn redirect_and_mocking_answer_without_the_upstream() {
    let gw = start_gateway(wave1_config(start_echo_upstream()));
    let c = reqwest::blocking::Client::builder()
        .redirect(reqwest::redirect::Policy::none())
        .build()
        .unwrap();
    let r = c
        .get(format!("{}/insecure?a=1", gw.base))
        .header("host", "shop.test")
        .send()
        .unwrap();
    assert_eq!(r.status(), 301);
    assert_eq!(r.headers()["location"], "https://shop.test/insecure?a=1");
    let r = c.get(format!("{}/mock?id=9", gw.base)).send().unwrap();
    assert_eq!(r.status(), 201);
    assert_eq!(r.text().unwrap(), "{\"id\":\"9\"}");
}

fn block3_config(upstream: u16) -> Value {
    let up = json!({"nodes": {format!("127.0.0.1:{upstream}"): 1}});
    json!({
        "routes": [
            {"id": "rewrite-body", "uri": "/chunked/*", "upstream": up,
             "plugins": {"response-rewrite": {
                 "filters": [{"regex": "\"method\":\"GET\"", "replace": "\"method\":\"HIDDEN\""}],
                 "headers": {"set": {"x-status": "$status"}}}}},
            {"id": "rewrite-reply", "uri": "/private", "upstream": up,
             "plugins": {"key-auth": {},
                         "response-rewrite": {"vars": [["status", "==", 401]], "status_code": 403,
                                              "body": "{\"error\":\"forbidden\"}"}}},
            {"id": "breaker", "uri": "/status/*", "upstream": up,
             "plugins": {"api-breaker": {"break_response_code": 502, "break_response_body": "open",
                                         "unhealthy": {"http_statuses": [500], "failures": 2}}}},
            {"id": "csrf", "uri": "/form", "upstream": up,
             "plugins": {"csrf": {"key": "s3cret", "name": "x-csrf"}}},
            {"id": "split", "uri": "/split", "upstream": up,
             "plugins": {"traffic-split": {"rules": [{
                 "match": [{"vars": [["http_x_canary", "==", "1"]]}],
                 "weighted_upstreams": [{"upstream": {
                     "nodes": {format!("127.0.0.1:{upstream}"): 1},
                     "pass_host": "rewrite", "upstream_host": "canary.internal"}}]}]}}}
        ],
        "consumers": [{"username": "alice", "plugins": {"key-auth": {"key": "alice-key"}}}]
    })
}

#[test]
fn plugin_replies_send_one_content_type() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let json_type = json!({"Content-Type": "application/json"});
    let gw = start_gateway(json!({"routes": [
        {"id": "fault", "uri": "/fault", "upstream": up,
         "plugins": {"fault-injection": {"abort": {"http_status": 503, "body": "{}",
                                                   "headers": json_type}}}},
        {"id": "script", "uri": "/script", "upstream": up,
         "plugins": {"script": {"source":
             "function request(r) { return r.respond(200, {a: 1}, {\"content-type\": \"application/problem+json\"}); }"}}},
        {"id": "breaker", "uri": "/status/*", "upstream": up,
         "plugins": {"api-breaker": {"break_response_code": 503, "break_response_body": "{}",
                                     "break_response_headers": [{"key": "Content-Type", "value": "application/json"}],
                                     "unhealthy": {"http_statuses": [500], "failures": 1}}}}
    ]}));
    let c = client();
    let types = |r: &reqwest::blocking::Response| -> Vec<String> {
        r.headers()
            .get_all("content-type")
            .iter()
            .map(|v| v.to_str().unwrap().to_string())
            .collect()
    };
    let r = c.get(format!("{}/fault", gw.base)).send().unwrap();
    assert_eq!(r.status(), 503);
    assert_eq!(types(&r), ["application/json"]);
    let r = c.get(format!("{}/script", gw.base)).send().unwrap();
    assert_eq!(r.status(), 200);
    assert_eq!(types(&r), ["application/problem+json"]);
    // one failure opens the breaker, which then answers itself
    let r = c.get(format!("{}/status/500/x", gw.base)).send().unwrap();
    assert_eq!(r.status(), 500);
    let r = c.get(format!("{}/status/500/x", gw.base)).send().unwrap();
    assert_eq!(r.status(), 503);
    assert_eq!(types(&r), ["application/json"]);
}

#[test]
fn response_rewrite_filters_a_streamed_body() {
    let gw = start_gateway(block3_config(start_echo_upstream()));
    let c = client();
    for _ in 0..2 {
        // twice on one keep-alive connection: the rewritten body is framed right
        let r = c.get(format!("{}/chunked/a", gw.base)).send().unwrap();
        assert_eq!(r.status(), 200);
        assert_eq!(r.headers()["x-status"], "200");
        assert!(r.headers().get("content-length").is_none());
        let body: Value = r.json().unwrap();
        assert_eq!(body["method"], "HIDDEN");
        assert_eq!(body["path"], "/chunked/a");
    }
}

#[test]
fn response_rewrite_applies_to_plugin_replies() {
    let gw = start_gateway(block3_config(start_echo_upstream()));
    let c = client();
    let r = c.get(format!("{}/private", gw.base)).send().unwrap();
    assert_eq!(r.status(), 403);
    assert_eq!(r.headers()["content-length"], "21");
    assert_eq!(r.text().unwrap(), "{\"error\":\"forbidden\"}");
    // an authorized request is proxied untouched
    let r = c
        .get(format!("{}/private", gw.base))
        .header("apikey", "alice-key")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
}

#[test]
fn api_breaker_cuts_off_a_failing_upstream() {
    let gw = start_gateway(block3_config(start_echo_upstream()));
    let c = client();
    let get = |path: &str| c.get(format!("{}{path}", gw.base)).send().unwrap();
    assert_eq!(get("/status/500/x").status(), 500);
    assert_eq!(get("/status/500/x").status(), 500);
    let r = get("/status/500/x");
    assert_eq!(r.status(), 502);
    assert_eq!(r.text().unwrap(), "open");
    assert_eq!(
        get("/status/200/y").status(),
        200,
        "other URIs still served"
    );
}

#[test]
fn csrf_hands_out_tokens_and_checks_them() {
    let gw = start_gateway(block3_config(start_echo_upstream()));
    let c = client();
    let r = c.get(format!("{}/form", gw.base)).send().unwrap();
    assert_eq!(r.status(), 200);
    let cookie = r.headers()["set-cookie"].to_str().unwrap().to_string();
    let token = cookie
        .strip_prefix("x-csrf=")
        .and_then(|c| c.split(';').next())
        .unwrap()
        .to_string();
    let r = c.post(format!("{}/form", gw.base)).send().unwrap();
    assert_eq!(r.status(), 401);
    assert!(
        r.headers().get("set-cookie").is_some(),
        "rejections get a token too"
    );
    let r = c
        .post(format!("{}/form", gw.base))
        .header("x-csrf", &token)
        .header("cookie", format!("x-csrf={token}"))
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
}

#[test]
fn traffic_split_sends_matching_requests_to_another_upstream() {
    let gw = start_gateway(block3_config(start_echo_upstream()));
    let c = client();
    let host = |canary: bool| {
        let mut req = c.get(format!("{}/split", gw.base));
        if canary {
            req = req.header("x-canary", "1");
        }
        let body: Value = req.send().unwrap().json().unwrap();
        body["headers"]["host"].as_str().unwrap().to_string()
    };
    assert_eq!(host(true), "canary.internal");
    assert_ne!(
        host(false),
        "canary.internal",
        "the route's upstream, pass_host pass"
    );
}

fn body_config(upstream: u16) -> Value {
    let up = json!({"nodes": {format!("127.0.0.1:{upstream}"): 1}});
    json!({
        "routes": [
            {"id": "validate", "uri": "/orders", "upstream": up,
             "plugins": {"request-validation": {"body_schema": {
                 "type": "object", "required": ["item"],
                 "properties": {"item": {"type": "string"}, "qty": {"type": "integer", "default": 1}}}}}},
            {"id": "small", "uri": "/small", "upstream": up,
             "plugins": {"client-control": {"max_body_size": 10}}},
            {"id": "signed", "uri": "/signed", "upstream": up,
             "plugins": {"hmac-auth": {"validate_request_body": true}}},
            {"id": "dead", "uri": "/dead", "upstream": {"nodes": {"127.0.0.1:1": 1}}}
        ],
        "consumers": [{"username": "ann", "plugins": {
            "hmac-auth": {"key_id": "ann-key", "secret_key": "s3cret"}}}]
    })
}

#[test]
fn request_validation_checks_and_forwards_the_body() {
    let gw = start_gateway(body_config(start_echo_upstream()));
    let c = client();
    let post = |body: String| {
        c.post(format!("{}/orders", gw.base))
            .body(body)
            .send()
            .unwrap()
    };
    let r = post(r#"{"item": "book"}"#.into());
    assert_eq!(r.status(), 200);
    let echoed: Value = r.json().unwrap();
    let sent: Value = serde_json::from_str(echoed["body"].as_str().unwrap()).unwrap();
    assert_eq!(
        sent,
        json!({"item": "book", "qty": 1}),
        "the validated JSON, defaults included"
    );

    let r = post(r#"{"qty": 2}"#.into());
    assert_eq!(r.status(), 400);
    assert_eq!(r.text().unwrap(), "property \"item\" is required");

    // bodies over Pingora's 64 KiB replay buffer are sent whole
    let item = "x".repeat(3 << 20);
    let r = post(format!(r#"{{"item": "{item}"}}"#));
    assert_eq!(r.status(), 200);
    let echoed: Value = r.json().unwrap();
    let sent: Value = serde_json::from_str(echoed["body"].as_str().unwrap()).unwrap();
    assert_eq!(sent, json!({"item": item, "qty": 1}));
}

#[test]
fn large_bodies_read_by_the_plugins_reach_the_upstream_whole() {
    let up = start_echo_upstream();
    let gw = start_gateway(json!({
        "routes": [{"id": "gql", "uri": "/graphql",
                    "upstream": {"nodes": {format!("127.0.0.1:{up}"): 1}},
                    "plugins": {"graphql-depth-limit": {"max_depth": 3}}}]
    }));
    let c = client();
    let url = format!("{}/graphql", gw.base);
    // around the buffer's size and far over it, unchanged by the plugin
    for size in [65_535, 65_536, 65_537, 131_072, 1 << 20, 5 << 20] {
        let pad = "y".repeat(size);
        let body = json!({"query": "{ a { b } }", "variables": {"pad": pad}}).to_string();
        let r = c
            .post(&url)
            .header("content-type", "application/json")
            .body(body.clone())
            .send()
            .unwrap();
        assert_eq!(r.status(), 200, "{size}");
        let echoed: Value = r.json().unwrap();
        assert_eq!(echoed["body"].as_str(), Some(body.as_str()), "{size}");
    }
    // still checked: the plugin saw the whole body
    let deep =
        json!({"query": "{ a { b { c { d } } } }", "variables": {"pad": "z".repeat(1 << 20)}});
    let r = c.post(&url).body(deep.to_string()).send().unwrap();
    assert_eq!(r.status(), 400);
    // without a declared length, what the replay buffer holds only
    let chunked = |n: usize| {
        let body = json!({"query": "{ a }", "variables": {"pad": "w".repeat(n)}}).to_string();
        let r = c
            .post(&url)
            .body(reqwest::blocking::Body::new(std::io::Cursor::new(
                body.into_bytes(),
            )))
            .send()
            .unwrap();
        r.status()
    };
    assert_eq!(chunked(1000), 200);
    assert_eq!(chunked(100_000), 413);
}

#[test]
fn client_control_limits_declared_and_streamed_bodies() {
    let gw = start_gateway(body_config(start_echo_upstream()));
    let c = client();
    let url = format!("{}/small", gw.base);
    assert_eq!(
        c.post(&url).body("0123456789").send().unwrap().status(),
        200
    );
    assert_eq!(
        c.post(&url).body("0123456789x").send().unwrap().status(),
        413
    );
    // chunked: no length up front, cut while streaming
    let stream = reqwest::blocking::Body::new(std::io::Cursor::new(vec![b'a'; 4096]));
    let r = c.post(&url).body(stream).send().unwrap();
    assert_eq!(r.status(), 413);
}

#[test]
fn hmac_auth_signs_headers_and_body() {
    use base64::Engine;
    use openssl::{hash::MessageDigest, pkey::PKey, sign::Signer};
    let gw = start_gateway(body_config(start_echo_upstream()));
    let b64 = |b: &[u8]| base64::engine::general_purpose::STANDARD.encode(b);
    let body = r#"{"total":10}"#;
    let digest = format!("SHA-256={}", b64(&openssl::sha::sha256(body.as_bytes())));
    let date = httpdate_now();
    let signing = format!("ann-key\ndate: {date}\ndigest: {digest}\n");
    let key = PKey::hmac(b"s3cret").unwrap();
    let mut signer = Signer::new(MessageDigest::sha256(), &key).unwrap();
    signer.update(signing.as_bytes()).unwrap();
    let sig = b64(&signer.sign_to_vec().unwrap());
    let auth = format!(
        "Signature keyId=\"ann-key\",algorithm=\"hmac-sha256\",headers=\"date digest\",signature=\"{sig}\""
    );
    let c = client();
    let send = |body: &str| {
        c.post(format!("{}/signed", gw.base))
            .header("authorization", &auth)
            .header("date", &date)
            .header("digest", &digest)
            .body(body.to_string())
            .send()
            .unwrap()
    };
    let r = send(body);
    assert_eq!(r.status(), 200);
    let echoed: Value = r.json().unwrap();
    assert_eq!(echoed["headers"]["x-consumer-username"], "ann");
    assert_eq!(
        echoed["body"], body,
        "the body reaches the upstream unchanged"
    );
    assert_eq!(
        send(r#"{"total":1000}"#).status(),
        401,
        "body does not match the digest"
    );
}

/// The current time as an HTTP date.
fn httpdate_now() -> String {
    let out = std::process::Command::new("date")
        .args(["-u", "+%a, %d %b %Y %H:%M:%S GMT"])
        .env("LC_ALL", "C")
        .output()
        .unwrap();
    String::from_utf8(out.stdout).unwrap().trim().to_string()
}

#[test]
fn upstream_failures_answer_nginx_style_pages() {
    let gw = start_gateway(body_config(start_echo_upstream()));
    let r = client().get(format!("{}/dead", gw.base)).send().unwrap();
    assert_eq!(r.status(), 502);
    let page = r.text().unwrap();
    assert!(page.contains("<title>502 Bad Gateway</title>"), "{page}");
}

fn forward_auth_config(upstream: u16) -> Value {
    let up = json!({"nodes": {format!("127.0.0.1:{upstream}"): 1}});
    let auth = |path: &str| format!("http://127.0.0.1:{upstream}{path}");
    json!({"routes": [
        {"id": "fa", "uri": "/fa", "upstream": up, "plugins": {"forward-auth": {
            "uri": auth("/auth/check"), "request_headers": ["Authorization"],
            "upstream_headers": ["X-User-ID"]}}},
        {"id": "fa-deny", "uri": "/fa-deny", "upstream": up, "plugins": {"forward-auth": {
            "uri": auth("/status/401/auth/check"), "request_method": "POST",
            "client_headers": ["Content-Type"]}}},
        {"id": "fa-down", "uri": "/fa-down", "upstream": up, "plugins": {"forward-auth": {
            "uri": "http://127.0.0.1:1/auth"}}}
    ]})
}

#[test]
fn forward_auth_asks_a_service_before_proxying() {
    let gw = start_gateway(forward_auth_config(start_echo_upstream()));
    let c = client();

    // allowed: the upstream gets the service's user, not the client's
    let r = c
        .get(format!("{}/fa?q=1", gw.base))
        .header("authorization", "Bearer t")
        .header("x-user-id", "admin")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let echoed: Value = r.json().unwrap();
    assert_eq!(echoed["path"], "/fa?q=1");
    assert_eq!(echoed["headers"]["x-user-id"], "u-42");

    // refused: the service's status and body go back; POST sends the body
    let r = c
        .post(format!("{}/fa-deny", gw.base))
        .body("let me in")
        .send()
        .unwrap();
    assert_eq!(r.status(), 401);
    assert_eq!(r.headers()["content-type"], "application/json");
    let seen: Value = r.json().unwrap();
    assert_eq!(seen["method"], "POST");
    assert_eq!(seen["body"], "let me in");
    assert_eq!(seen["headers"]["x-forwarded-method"], "POST");
    assert_eq!(seen["headers"]["x-forwarded-uri"], "/fa-deny");

    // the service is down: status_on_error
    let r = c.get(format!("{}/fa-down", gw.base)).send().unwrap();
    assert_eq!(r.status(), 403);
}

fn gunzip(data: &[u8]) -> String {
    use std::io::Read;
    let mut out = String::new();
    flate2::read::GzDecoder::new(data)
        .read_to_string(&mut out)
        .expect("a gzip body");
    out
}

#[test]
fn gzip_compresses_proxied_streamed_and_plugin_responses() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let gz = json!({"types": ["application/json"], "min_length": 1, "vary": true});
    let gw = start_gateway(json!({"routes": [
        {"id": "gz", "uri": "/gz", "upstream": up, "plugins": {"gzip": gz}},
        {"id": "gz-chunked", "uri": "/chunked/gz", "upstream": up, "plugins": {"gzip": gz,
            "response-rewrite": {"filters": [{"regex": "chunked", "replace": "CHUNKED"}]}}},
        {"id": "gz-blocked", "uri": "/gz-blocked", "upstream": up, "plugins": {"gzip": gz,
            "uri-blocker": {"block_rules": ["blocked"], "rejected_code": 403,
                            "rejected_msg": "no"}}},
        {"id": "gz-fail", "uri": "/status/500/gz", "upstream": up, "plugins": {"gzip": gz}}
    ]}));
    let c = client();
    let get = |path: &str, accept: Option<&str>| {
        let mut r = c.get(format!("{}{path}", gw.base));
        if let Some(a) = accept {
            r = r.header("accept-encoding", a);
        }
        r.send().unwrap()
    };

    let r = get("/gz", Some("gzip"));
    assert_eq!(r.status(), 200);
    assert_eq!(r.headers()["content-encoding"], "gzip");
    assert_eq!(r.headers()["vary"], "Accept-Encoding");
    let echoed: Value = serde_json::from_str(&gunzip(&r.bytes().unwrap())).unwrap();
    assert_eq!(echoed["path"], "/gz");

    // the client does not take gzip: plain body, Vary still set
    let r = get("/gz", None);
    assert!(r.headers().get("content-encoding").is_none());
    assert_eq!(r.headers()["vary"], "Accept-Encoding");
    let _: Value = r.json().unwrap();

    // a streamed body, filtered by response-rewrite first
    let r = get("/chunked/gz", Some("gzip"));
    assert_eq!(r.headers()["content-encoding"], "gzip");
    let body = gunzip(&r.bytes().unwrap());
    assert!(body.contains("/CHUNKED/gz"), "{body}");

    // a plugin's reply is compressed too
    let r = get("/gz-blocked", Some("gzip"));
    assert_eq!(r.status(), 403);
    assert_eq!(r.headers()["content-encoding"], "gzip");
    assert!(gunzip(&r.bytes().unwrap()).contains("no"));

    // nginx compresses only 200, 403 and 404
    let r = get("/status/500/gz", Some("gzip"));
    assert_eq!(r.status(), 500);
    assert!(r.headers().get("content-encoding").is_none());
}

/// A server that records the raw requests it gets and answers 200.
fn start_recorder() -> (u16, std::sync::Arc<std::sync::Mutex<Vec<String>>>) {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    let seen = std::sync::Arc::new(std::sync::Mutex::new(Vec::new()));
    let kept = seen.clone();
    thread::spawn(move || {
        for mut stream in listener.incoming().flatten() {
            let mut buf = Vec::new();
            let mut chunk = [0u8; 4096];
            loop {
                let n = stream.read(&mut chunk).unwrap_or(0);
                if n == 0 {
                    break;
                }
                buf.extend_from_slice(&chunk[..n]);
                let text = String::from_utf8_lossy(&buf).to_ascii_lowercase();
                if let Some(end) = text.find("\r\n\r\n") {
                    let len = text[..end]
                        .lines()
                        .find_map(|l| l.strip_prefix("content-length:"))
                        .and_then(|v| v.trim().parse::<usize>().ok())
                        .unwrap_or(0);
                    if buf.len() >= end + 4 + len {
                        break;
                    }
                }
            }
            kept.lock()
                .unwrap()
                .push(String::from_utf8_lossy(&buf).into_owned());
            let _ = stream
                .write_all(b"HTTP/1.1 200 OK\r\ncontent-length: 0\r\nconnection: close\r\n\r\n");
        }
    });
    (port, seen)
}

/// Waits up to two seconds for `n` recorded requests.
fn wait_for(seen: &std::sync::Mutex<Vec<String>>, n: usize) -> Vec<String> {
    for _ in 0..200 {
        if seen.lock().unwrap().len() >= n {
            break;
        }
        thread::sleep(Duration::from_millis(10));
    }
    seen.lock().unwrap().clone()
}

#[test]
fn proxy_mirror_copies_requests_that_pass_the_plugins() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let (shadow, seen) = start_recorder();
    let host = format!("http://127.0.0.1:{shadow}");
    let gw = start_gateway(json!({"routes": [
        {"id": "m", "uri": "/m/*", "upstream": up, "plugins": {
            "proxy-mirror": {"host": host},
            "proxy-rewrite": {"headers": {"X-Rewritten": "1"}}}},
        {"id": "m-path", "uri": "/m-path", "upstream": up, "plugins": {
            "proxy-mirror": {"host": host, "path": "/shadow"}}},
        {"id": "m-auth", "uri": "/m-auth", "upstream": up, "plugins": {
            "proxy-mirror": {"host": host}, "key-auth": {}}}
    ]}));
    let c = client();

    let r = c.get(format!("{}/m/a?q=1", gw.base)).send().unwrap();
    assert_eq!(r.status(), 200);
    let copies = wait_for(&seen, 1);
    let copy = copies[0].to_ascii_lowercase();
    assert!(copy.starts_with("get /m/a?q=1 http/1.1\r\n"), "{copy}");
    assert!(copy.contains("\r\nx-rewritten: 1\r\n"), "{copy}");

    let r = c
        .post(format!("{}/m/b", gw.base))
        .body("mirrored body")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let copies = wait_for(&seen, 2);
    assert!(copies[1].starts_with("POST /m/b HTTP/1.1"), "{}", copies[1]);
    assert!(
        copies[1].ends_with("\r\n\r\nmirrored body"),
        "{}",
        copies[1]
    );

    c.get(format!("{}/m-path?x=2", gw.base)).send().unwrap();
    let copies = wait_for(&seen, 3);
    assert!(
        copies[2].starts_with("GET /shadow?x=2 HTTP/1.1"),
        "{}",
        copies[2]
    );

    // refused by a plugin: nothing is copied
    let r = c.get(format!("{}/m-auth", gw.base)).send().unwrap();
    assert_eq!(r.status(), 401);
    thread::sleep(Duration::from_millis(200));
    assert_eq!(seen.lock().unwrap().len(), 3);
}

/// The JSON bodies the recorder got.
fn recorded_json(seen: &std::sync::Mutex<Vec<String>>, n: usize) -> Vec<Value> {
    wait_for(seen, n)
        .iter()
        .map(|raw| {
            let body = raw.split_once("\r\n\r\n").map_or("", |(_, b)| b);
            serde_json::from_str(body).unwrap_or_else(|e| panic!("{e}: {raw}"))
        })
        .collect()
}

#[test]
fn http_logger_sends_what_each_request_did() {
    let upstream = start_echo_upstream();
    let up = json!({"nodes": {format!("127.0.0.1:{upstream}"): 1}});
    let (sink, seen) = start_recorder();
    let logger = |extra: Value| {
        let mut conf = json!({"uri": format!("http://127.0.0.1:{sink}/log"), "batch_max_size": 1});
        conf.as_object_mut()
            .unwrap()
            .extend(extra.as_object().unwrap().clone());
        conf
    };
    let gw = start_gateway(json!({"routes": [
        {"id": "full", "uri": "/log/full", "upstream": up, "plugins": {
            "http-logger": logger(json!({"include_req_body": true, "include_resp_body": true})),
            "proxy-rewrite": {"headers": {"X-Added": "1"}}}},
        {"id": "fmt", "uri": "/log/fmt", "upstream": up, "plugins": {
            "http-logger": logger(json!({"log_format": {
                "st": "$status", "m": "$request_method", "ua": "$http_user_agent",
                "up": "$upstream_addr", "rt": "$request_time", "rb": "$request_body"}})),
            "key-auth": {}}}
    ], "consumers": [{"username": "ann", "plugins": {"key-auth": {"key": "ann-key"}}}]}));
    let c = client();

    let r = c
        .post(format!("{}/log/full?a=1&a=2&b", gw.base))
        .header("user-agent", "e2e")
        .body("hello log")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let echoed = r.text().unwrap();
    let e = &recorded_json(&seen, 1)[0];
    assert_eq!(e["route_id"], "full");
    assert_eq!(e["request"]["method"], "POST");
    assert_eq!(e["request"]["uri"], "/log/full?a=1&a=2&b");
    assert_eq!(
        e["request"]["querystring"],
        json!({"a": ["1", "2"], "b": true})
    );
    assert_eq!(e["request"]["headers"]["x-added"], "1");
    assert_eq!(e["request"]["headers"]["user-agent"], "e2e");
    assert_eq!(e["request"]["body"], "hello log");
    assert!(e["request"]["size"].as_u64().unwrap() > 9);
    assert_eq!(e["response"]["status"], 200);
    assert_eq!(e["response"]["body"], echoed);
    assert!(e["response"]["size"].as_u64().unwrap() > echoed.len() as u64);
    assert_eq!(e["upstream"], format!("127.0.0.1:{upstream}"));
    assert_eq!(e["client_ip"], "127.0.0.1");
    assert!(e["latency"].as_f64().unwrap() >= 0.0);
    assert!(e["upstream_latency"].as_f64().is_some());

    // a custom format; a request refused by a plugin is logged too
    let r = c
        .put(format!("{}/log/fmt", gw.base))
        .header("apikey", "ann-key")
        .body("xx")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let r = c.get(format!("{}/log/fmt", gw.base)).send().unwrap();
    assert_eq!(r.status(), 401);
    let logs = recorded_json(&seen, 3);
    let ok = &logs[1];
    assert_eq!(ok["st"], 200);
    assert_eq!(ok["m"], "PUT");
    assert_eq!(ok["up"], format!("127.0.0.1:{upstream}"));
    assert_eq!(ok["rb"], "xx");
    assert_eq!(ok["route_id"], "fmt");
    assert!(ok["rt"].is_number());
    let refused = &logs[2];
    assert_eq!(refused["st"], 401);
    assert!(refused.get("up").is_none());
}

#[test]
fn openid_connect_lets_valid_bearer_tokens_through_with_their_claims() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let oidc = json!({"client_id": "c", "discovery": "http://127.0.0.1:1/disc",
        "bearer_only": true, "public_key": include_str!("fixtures/jwt-rs256-test.pub"),
        "claim_validator": {"issuer": {"valid_issuers": ["https://idp.example"]}},
        "upstream_headers": [{"header": "X-Sub", "path": ["sub"]}]});
    let gw = start_gateway(json!({"routes": [
        {"id": "oidc", "uri": "/oidc", "upstream": up, "plugins": {"openid-connect": oidc}}
    ]}));
    let c = client();
    let exp = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_secs()
        + 3600;
    let claims = json!({"iss": "https://idp.example", "sub": "u1", "exp": exp});
    let token = jsonwebtoken::encode(
        &jsonwebtoken::Header::new(jsonwebtoken::Algorithm::RS256),
        &claims,
        &jsonwebtoken::EncodingKey::from_rsa_pem(include_bytes!("fixtures/jwt-rs256-test.key"))
            .unwrap(),
    )
    .unwrap();

    let r = c
        .get(format!("{}/oidc", gw.base))
        .header("authorization", format!("Bearer {token}"))
        .header("x-userinfo", "spoof")
        .header("x-sub", "admin")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let echoed: Value = r.json().unwrap();
    assert_eq!(echoed["headers"]["x-access-token"], token.as_str());
    assert_eq!(echoed["headers"]["x-sub"], "u1");
    use base64::Engine;
    let info = base64::engine::general_purpose::STANDARD
        .decode(echoed["headers"]["x-userinfo"].as_str().unwrap())
        .unwrap();
    assert_eq!(serde_json::from_slice::<Value>(&info).unwrap(), claims);

    let r = c.get(format!("{}/oidc", gw.base)).send().unwrap();
    assert_eq!(r.status(), 401);
    assert_eq!(r.headers()["www-authenticate"], "Bearer realm=\"apisix\"");
}

#[test]
fn graphql_plugins_check_the_query_of_the_body() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let gw = start_gateway(json!({"routes": [
        {"id": "gql", "uri": "/graphql", "upstream": up, "plugins": {
            "graphql-depth-limit": {"max_depth": 2},
            "graphql-introspection-guard": {}}}
    ]}));
    let c = client();
    let post = |query: &str| {
        c.post(format!("{}/graphql", gw.base))
            .header("content-type", "application/json")
            .body(json!({ "query": query }).to_string())
            .send()
            .unwrap()
    };
    let r = post("{ me { id } }");
    assert_eq!(r.status(), 200);
    let echoed: Value = r.json().unwrap();
    // the body read for the plugins still goes upstream
    assert_eq!(
        echoed["body"],
        json!({"query": "{ me { id } }"}).to_string()
    );
    let r = post("{ a { b { c } } }");
    assert_eq!(r.status(), 400);
    assert_eq!(
        r.text().unwrap(),
        "{\"message\":\"GraphQL query depth (3) exceeds maximum of 2\"}\n"
    );
    assert_eq!(post("{ __schema { types } }").status(), 403);
}

#[test]
fn threat_protection_scans_queries_and_bodies() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let gw = start_gateway(json!({"routes": [
        {"id": "tp", "uri": "/tp", "upstream": up, "plugins": {
            "threat-protection": {"json": {"max_depth": 2}}}}
    ]}));
    let c = client();
    let r = c
        .post(format!("{}/tp?q=fine", gw.base))
        .header("content-type", "application/json")
        .body(r#"{"a":1}"#)
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let echoed: Value = r.json().unwrap();
    assert_eq!(echoed["body"], r#"{"a":1}"#);
    let r = c
        .get(format!("{}/tp?q=%3Cscript%3E", gw.base))
        .send()
        .unwrap();
    assert_eq!(r.status(), 403);
    assert_eq!(
        r.text().unwrap(),
        "{\"message\":\"Threat detected: XSS pattern detected in query parameter 'q'\"}\n"
    );
    let r = c
        .post(format!("{}/tp", gw.base))
        .header("content-type", "application/json")
        .body(r#"{"a":{"b":1}}"#)
        .send()
        .unwrap();
    assert_eq!(r.status(), 403);
}

#[test]
fn data_masking_masks_proxied_json_plain_chunked_or_gzipped() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let dm = json!({"rules": [{"path": "$.headers.x-cpf"},
        {"path": "$.headers.x-mail", "strategy": "email"}]});
    let gw = start_gateway(json!({"routes": [
        {"id": "dm", "uri": "/*", "upstream": up, "plugins": {"data-masking": dm}}
    ]}));
    let c = client();
    for path in ["/plain", "/chunked/x", "/gzip/x"] {
        let r = c
            .get(format!("{}{path}", gw.base))
            .header("x-cpf", "123.456.789-00")
            .header("x-mail", "joana@example.com")
            .header("accept-encoding", "identity")
            .send()
            .unwrap();
        assert_eq!(r.status(), 200, "{path}");
        assert!(r.headers().get("content-encoding").is_none(), "{path}");
        let echoed: Value = r.json().unwrap();
        assert_eq!(echoed["headers"]["x-cpf"], "***", "{path}");
        assert_eq!(echoed["headers"]["x-mail"], "j****@example.com", "{path}");
        assert_eq!(echoed["path"], path);
    }
}

#[test]
fn http_callout_enriches_the_request_with_the_answer() {
    let port = start_echo_upstream();
    let up = json!({"nodes": {format!("127.0.0.1:{port}"): 1}});
    // a host name: private IPv4 literals are refused as SSRF
    let co = json!({"uri": format!("http://localhost:{port}/lookup/$arg_id"),
        "extract": [{"source": "$.path", "target_header": "X-Looked-Up"}]});
    let blocked = json!({"uri": "http://127.0.0.1/x", "exit_on_error": true});
    let gw = start_gateway(json!({"routes": [
        {"id": "co", "uri": "/co", "upstream": up, "plugins": {"http-callout": co}},
        {"id": "co-ssrf", "uri": "/co-ssrf", "upstream": up, "plugins": {"http-callout": blocked}}
    ]}));
    let c = client();
    let r = c.get(format!("{}/co?id=42", gw.base)).send().unwrap();
    assert_eq!(r.status(), 200);
    let echoed: Value = r.json().unwrap();
    assert_eq!(echoed["headers"]["x-looked-up"], "/lookup/42");
    let r = c.get(format!("{}/co-ssrf", gw.base)).send().unwrap();
    assert_eq!(r.status(), 503);
}

#[test]
fn http_callout_runs_on_the_response_and_after_it() {
    let port = start_echo_upstream();
    let up = json!({"nodes": {format!("127.0.0.1:{port}"): 1}});
    let (audit, seen) = start_recorder();
    // a host name: private IPv4 literals are refused as SSRF
    let check = |refuse: &str| {
        json!({"phase": "response",
            "uri": format!("http://localhost:{port}/check?status=$status&type=$upstream_http_content_type"),
            "exit_on_error": true, "error_status": 502, "error_message": "refused",
            "error_condition": [["$.path", "~~", refuse]],
            "extract": [{"source": "$.path", "target_header": "X-Checked"}]})
    };
    let gw = start_gateway(json!({"routes": [
        {"id": "passes", "uri": "/passes", "upstream": up,
         "plugins": {"http-callout": check("nothing-matches")}},
        {"id": "refused", "uri": "/refused", "upstream": up,
         "plugins": {"http-callout": check("status=200")}},
        {"id": "audited", "uri": "/audited", "upstream": up,
         "plugins": {"http-callout": {"phase": "log", "method": "POST",
            "uri": format!("http://localhost:{audit}/audit$uri"),
            "body": "{\"status\": $status, \"response\": $response_body}"}}}
    ]}));
    let c = client();
    let r = c.get(format!("{}/passes", gw.base)).send().unwrap();
    assert_eq!(r.status(), 200);
    assert_eq!(
        r.headers()["x-checked"],
        "/check?status=200&type=application/json"
    );
    let echoed: Value = r.json().unwrap();
    assert_eq!(echoed["path"], "/passes");

    let r = c.get(format!("{}/refused", gw.base)).send().unwrap();
    assert_eq!(r.status(), 502);
    assert_eq!(r.text().unwrap(), "{\"message\":\"refused\"}\n");

    let r = c.get(format!("{}/audited?x=1", gw.base)).send().unwrap();
    assert_eq!(r.status(), 200);
    let sent: Value = r.json().unwrap();
    let audit = &recorded_json(&seen, 1)[0];
    assert_eq!(audit["status"], 200);
    assert_eq!(audit["response"], sent);
    assert!(
        wait_for(&seen, 1)[0].starts_with("post /audit/audited ")
            || wait_for(&seen, 1)[0].starts_with("POST /audit/audited "),
        "{}",
        wait_for(&seen, 1)[0]
    );
}

#[test]
fn hmac_signature_checks_webhook_bodies() {
    use openssl::{hash::MessageDigest, pkey::PKey, sign::Signer};
    let mut config = base_config(start_echo_upstream());
    config["routes"].as_array_mut().unwrap().push(json!({
        "id": "hook", "uri": "/hook", "upstream_id": "u1",
        "plugins": {"hmac-signature": {"scheme": "github", "secret": "gh-secret"}}
    }));
    let gw = start_gateway(config);
    let body = r#"{"action":"opened","number":7}"#;
    let key = PKey::hmac(b"gh-secret").unwrap();
    let mut s = Signer::new(MessageDigest::sha256(), &key).unwrap();
    s.update(body.as_bytes()).unwrap();
    let sig: String = s
        .sign_to_vec()
        .unwrap()
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect();
    let post = |sig: &str, body: &str| {
        client()
            .post(format!("{}/hook", gw.base))
            .header("x-hub-signature-256", format!("sha256={sig}"))
            .body(body.to_string())
            .send()
            .unwrap()
    };
    let ok = post(&sig, body);
    assert_eq!(ok.status(), 200);
    let echo: Value = ok.json().unwrap();
    assert_eq!(echo["body"], body, "the body goes on unchanged");
    assert_eq!(
        post(&sig, r#"{"action":"closed","number":7}"#).status(),
        401
    );
    let metrics = client().get(&gw.metrics).send().unwrap().text().unwrap();
    for outcome in ["ok", "invalid"] {
        let line =
            format!("fuseone_gw_hmac_signature_total{{outcome=\"{outcome}\",route=\"hook\"}} 1");
        assert!(metrics.contains(&line), "{line}");
    }
}

#[test]
fn client_ip_allowlist_checks_token_requests() {
    let mut config = base_config(start_echo_upstream());
    config["routes"].as_array_mut().unwrap().push(json!({
        "id": "kc-token", "uri": "/realms/r/protocol/openid-connect/token", "upstream_id": "u1",
        "plugins": {"client-ip-allowlist": {
            "client_id_source": "token_request", "max_body_size": 256,
            "rules": [{"client_id": "app-a", "ips": "127.0.0.1"},
                      {"client_id": "app-b", "ips": "10.0.0.0/8"}]}}
    }));
    let gw = start_gateway(config);
    let url = format!("{}/realms/r/protocol/openid-connect/token", gw.base);
    let post = |body: &str| {
        client()
            .post(&url)
            .header("content-type", "application/x-www-form-urlencoded")
            .body(body.to_string())
            .send()
            .unwrap()
    };
    let ok = post("grant_type=client_credentials&client_id=app-a&client_secret=s");
    assert_eq!(ok.status(), 200);
    let echo: Value = ok.json().unwrap();
    assert_eq!(
        echo["body"], "grant_type=client_credentials&client_id=app-a&client_secret=s",
        "the form goes on unchanged"
    );
    let refused = post("grant_type=client_credentials&client_id=app-b");
    assert_eq!(refused.status(), 403);
    let v: Value = refused.json().unwrap();
    assert_eq!(v["error_key"], "CLIENT_IP_ALLOWLIST_FORBIDDEN");
    assert_eq!(
        post("grant_type=urn:ietf:params:oauth:grant-type:uma-ticket&client_id=app-a").status(),
        400
    );
    let big = format!(
        "grant_type=client_credentials&client_id=app-a&pad={}",
        "x".repeat(400)
    );
    assert_eq!(post(&big).status(), 413);
    let preflight = client()
        .request(reqwest::Method::OPTIONS, &url)
        .send()
        .unwrap();
    assert_eq!(preflight.status(), 200);
    let metrics = client().get(&gw.metrics).send().unwrap().text().unwrap();
    for outcome in [
        "ok",
        "forbidden",
        "unsupported_grant",
        "too_large",
        "preflight",
    ] {
        let line = format!(
            "fuseone_gw_client_ip_allowlist_total{{outcome=\"{outcome}\",route=\"kc-token\"}} 1"
        );
        assert!(metrics.contains(&line), "{line}");
    }
}

#[test]
fn geoip_restriction_filters_clients_by_where_they_are() {
    let mut config = base_config(start_echo_upstream());
    config["routes"].as_array_mut().unwrap().push(json!({
        "id": "geo", "uri": "/geo/*", "upstream_id": "u1",
        "plugins": {
            "real-ip": {"source": "http_x_real_ip", "trusted_addresses": ["127.0.0.0/8"]},
            "geoip-restriction": {"allow": [{"country": "BR"}, {"continent": "AS"}]},
            "response-rewrite": {"headers": {"set": {
                "x-country": "$geoip_country_code", "x-city": "$geoip_city_name"}}}
        }
    }));
    // without a database the route is not served
    let bare = start_gateway(config.clone());
    assert_eq!(
        client()
            .get(format!("{}/geo/x", bare.base))
            .send()
            .unwrap()
            .status(),
        503
    );
    drop(bare);

    let dir = tempfile::tempdir().unwrap();
    let db = dir.path().join("geo.mmdb");
    std::fs::write(&db, fuseone_gw::geoip::testdb::sample()).unwrap();
    let gw = start_gateway_with(config, &["--geoip-database", db.to_str().unwrap()]);
    let get = |ip: &str| {
        client()
            .get(format!("{}/geo/x", gw.base))
            .header("x-real-ip", ip)
            .send()
            .unwrap()
    };
    let br = get("200.1.2.3");
    assert_eq!(br.status(), 200);
    assert_eq!(br.headers()["x-country"], "BR");
    assert_eq!(br.headers()["x-city"], "Sao Paulo");
    assert_eq!(get("2001:db8::1").status(), 200, "Asia");
    let pt = get("85.1.2.3");
    assert_eq!(pt.status(), 403);
    let v: Value = pt.json().unwrap();
    assert_eq!(v["error_key"], "GEOIP_FILTERING_INVALID");
    assert_eq!(get("8.8.8.8").status(), 403, "unknown");
    let metrics = client().get(&gw.metrics).send().unwrap().text().unwrap();
    for (outcome, n) in [("ok", 2), ("denied", 1), ("unknown", 1)] {
        let line = format!(
            "fuseone_gw_geoip_restriction_total{{outcome=\"{outcome}\",route=\"geo\"}} {n}"
        );
        assert!(metrics.contains(&line), "{line}");
    }
}

#[test]
fn script_changes_the_request_the_answer_and_its_body() {
    let port = start_echo_upstream();
    let up = json!({"nodes": {format!("127.0.0.1:{port}"): 1}});
    let source = r#"
        function request(r) {
            if (r.header("x-tenant") === undefined)
                return r.respond(400, {message: "tenant required"});
            r.setHeader("x-tier", r.header("x-tenant") === "acme" ? "gold" : "free");
            r.setVar("tier", r.header("x-tenant") === "acme" ? "gold" : "free");
            r.setPath("/v2" + r.path);
        }
        function response(r) {
            r.setHeader("x-tier", r.var("ctx_tier"));
            if (r.arg("deny")) r.respond(451, {message: "unavailable"});
        }
        function body(r, text) {
            const doc = JSON.parse(text);
            return JSON.stringify({path: doc.path, tier: doc.headers["x-tier"], status: r.status});
        }"#;
    let gw = start_gateway(json!({"routes": [
        {"id": "js", "uris": ["/js", "/gzip/js"], "upstream": up,
         "plugins": {"script": {"source": source}}}
    ]}));
    let c = client();
    let r = c.get(format!("{}/js", gw.base)).send().unwrap();
    assert_eq!(r.status(), 400);
    assert_eq!(r.text().unwrap(), r#"{"message":"tenant required"}"#);

    for path in ["/js", "/gzip/js"] {
        let r = c
            .get(format!("{}{path}?a=1", gw.base))
            .header("x-tenant", "acme")
            .send()
            .unwrap();
        assert_eq!(r.status(), 200, "{path}");
        assert_eq!(r.headers()["x-tier"], "gold");
        let body: Value = r.json().unwrap();
        assert_eq!(
            body,
            json!({"path": format!("/v2{path}?a=1"), "tier": "gold", "status": 200}),
            "{path}"
        );
    }

    let r = c
        .get(format!("{}/js?deny=1", gw.base))
        .header("x-tenant", "acme")
        .send()
        .unwrap();
    assert_eq!(r.status(), 451);
    assert_eq!(r.text().unwrap(), r#"{"message":"unavailable"}"#);

    let metrics = c.get(&gw.metrics).send().unwrap().text().unwrap();
    for (phase, outcome) in [
        ("request", "responded"),
        ("request", "ok"),
        ("response", "responded"),
        ("body", "ok"),
    ] {
        assert!(
            metrics.contains(&format!(
                "fuseone_gw_script_total{{outcome=\"{outcome}\",phase=\"{phase}\",route=\"js\"}}"
            )),
            "{phase} {outcome}: {metrics}"
        );
    }
}

#[test]
fn api_composition_answers_from_the_steps() {
    let port = start_echo_upstream();
    let up = json!({"nodes": {format!("127.0.0.1:{port}"): 1}});
    // host names: private IPv4 literals are refused as SSRF
    let ac = json!({"steps": [
            {"id": "a", "uri": format!("http://localhost:{port}/first/$arg_id"),
             "extract": [{"source": "$.path", "target": "p"}]},
            {"id": "b", "uri": format!("http://localhost:{port}/then$ctx.p")},
            {"id": "c", "uri": "http://127.0.0.1/x", "on_error": "fallback",
             "fallback_value": "{\"none\": true}"}],
        "response_template": "{\"first\": \"$ctx.p\", \"then\": $ctx.b, \"c\": $ctx.c}",
        "response_status": 201});
    let gw = start_gateway(json!({"routes": [
        {"id": "ac", "uri": "/ac", "upstream": up, "plugins": {"api-composition": ac}}
    ]}));
    let r = client().get(format!("{}/ac?id=7", gw.base)).send().unwrap();
    assert_eq!(r.status(), 201);
    assert_eq!(r.headers()["content-type"], "application/json");
    let body: Value = r.json().unwrap();
    assert_eq!(body["first"], "/first/7");
    assert_eq!(body["then"]["path"], "/then/first/7");
    assert_eq!(body["c"], json!({"none": true}));
}

#[test]
fn opentelemetry_traces_requests_with_fuseone_timing() {
    let port = start_echo_upstream();
    let up = json!({"nodes": {format!("127.0.0.1:{port}"): 1}});
    let (collector, seen) = start_recorder();
    // printable trace id bytes: the recorder keeps text
    let trace_id = "41424344454647484950515253545556";
    let gw = start_gateway(json!({
        "routes": [{"id": "ot", "name": "traced", "uri": "/ot/*", "upstream": up,
            "plugins": {"opentelemetry": {"sampler": {"name": "always_on"}}}}],
        "global_rules": [{"id": "g", "plugins": {"fuseone-timing": {}}}],
        "plugin_metadata": [{"id": "opentelemetry", "trace_id_source": "x-request-id",
            "collector": {"address": format!("127.0.0.1:{collector}")},
            "batch_span_processor": {"inactive_timeout": 0.05}}]
    }));
    let r = client()
        .get(format!("{}/ot/a", gw.base))
        .header("x-request-id", trace_id)
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let echoed: Value = r.json().unwrap();
    let parent = echoed["headers"]["traceparent"].as_str().unwrap();
    assert!(
        parent.starts_with(&format!("00-{trace_id}-")) && parent.ends_with("-01"),
        "{parent}"
    );
    let export = &wait_for(&seen, 1)[0];
    assert!(export.starts_with("POST /v1/traces "), "{export}");
    for s in [
        "ABCDEFGHIPQRSTUV",
        "GET /ot/*",
        "traced",
        "fuseone.rewrite_ms",
        "http.status_code",
    ] {
        assert!(export.contains(s), "{s} in {export}");
    }
}

/// One raw HTTP/1.1 exchange: the status line (empty if closed unanswered).
fn raw_exchange(base: &str, request: &[u8]) -> String {
    use std::io::{Read as _, Write as _};
    let addr = base.trim_start_matches("http://");
    let mut s = TcpStream::connect(addr).unwrap();
    s.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
    s.write_all(request).unwrap();
    let mut out = Vec::new();
    let mut buf = [0u8; 4096];
    while let Ok(n) = s.read(&mut buf) {
        if n == 0 {
            break;
        }
        out.extend_from_slice(&buf[..n]);
        if out.windows(4).any(|w| w == b"\r\n\r\n") {
            break;
        }
    }
    String::from_utf8_lossy(&out)
        .lines()
        .next()
        .unwrap_or_default()
        .to_string()
}

#[test]
fn hardened_request_parsing() {
    let up = start_echo_upstream();
    let gw = start_gateway(base_config(up));
    // transfer codings other than chunked: nginx's 501
    let te = b"POST /get HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: gzip, chunked\r\n\r\n0\r\n\r\n";
    assert_eq!(raw_exchange(&gw.base, te), "HTTP/1.1 501 Not Implemented");
    // traversal is resolved before routing; above the root is a bad request
    let up_root = b"GET /get/../.. HTTP/1.1\r\nHost: x\r\n\r\n";
    assert_eq!(raw_exchange(&gw.base, up_root), "HTTP/1.1 400 Bad Request");
    let back = b"GET /x/../get HTTP/1.1\r\nHost: x\r\n\r\n";
    assert!(raw_exchange(&gw.base, back).starts_with("HTTP/1.1 200 "));
}

#[test]
fn slow_headers_are_cut_off() {
    use std::io::{Read as _, Write as _};
    let up = start_echo_upstream();
    let gw = start_gateway_with(base_config(up), &["--client-header-timeout-secs", "1"]);
    let mut s = TcpStream::connect(gw.base.trim_start_matches("http://")).unwrap();
    s.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
    s.write_all(b"GET /get HTTP/1.1\r\nHost: x\r\n").unwrap();
    let started = Instant::now();
    // a byte every 300ms: each read is quick, the headers never end
    let mut closed = false;
    for _ in 0..20 {
        thread::sleep(Duration::from_millis(300));
        if s.write_all(b"X").is_err() {
            closed = true;
            break;
        }
        s.set_nonblocking(true).unwrap();
        let mut buf = [0u8; 64];
        let r = s.read(&mut buf);
        s.set_nonblocking(false).unwrap();
        if matches!(r, Ok(0)) || matches!(&r, Err(e) if e.kind() != std::io::ErrorKind::WouldBlock)
        {
            closed = true;
            break;
        }
    }
    assert!(closed, "still open after {:?}", started.elapsed());
    assert!(started.elapsed() < Duration::from_secs(4));
}

#[test]
fn platform_flows_apply_to_every_matching_route() {
    let mut config = base_config(start_echo_upstream());
    config["platform_flows"] = json!([
        // a deny list no route can lift
        {"id": "deny-internal", "uris": ["/secure/internal/*"],
         "plugins": {"ip-restriction": {"blacklist": ["127.0.0.1"]}}},
        // a header on every response
        {"id": "stamp", "stage": "post",
         "plugins": {"response-rewrite": {"headers": {"set": {"X-Platform": "on"}}}}},
        // a route's same-name plugin does not replace the flow's
        {"id": "env", "plugins": {"proxy-rewrite": {"headers": {"set": {"X-Platform-Env": "prod"}}}}}
    ]);
    let gw = start_gateway(config);
    let c = client();

    let resp = c.get(format!("{}/get", gw.base)).send().unwrap();
    assert_eq!(resp.status(), 200);
    assert_eq!(resp.headers().get("x-platform").unwrap(), "on");
    let echo: Value = resp.json().unwrap();
    assert_eq!(echo["headers"]["x-platform-env"], "prod");

    let resp = c.get(format!("{}/old/users", gw.base)).send().unwrap();
    let echo: Value = resp.json().unwrap();
    assert_eq!(echo["path"], "/new/users", "the route's own proxy-rewrite");
    assert_eq!(echo["headers"]["x-env"], "demo");
    assert_eq!(echo["headers"]["x-platform-env"], "prod", "and the flow's");

    let resp = c
        .get(format!("{}/secure/internal/x", gw.base))
        .header("apikey", "alice-key")
        .send()
        .unwrap();
    assert_eq!(resp.status(), 403);
    assert_eq!(
        c.get(format!("{}/nope", gw.base)).send().unwrap().status(),
        404,
        "flows run only on requests that matched a route"
    );
}

#[test]
fn a_flow_reads_bodies_only_where_it_applies() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let gw = start_gateway(json!({
        "routes": [
            {"id": "gql", "uri": "/graphql", "upstream": up},
            {"id": "upload", "uri": "/upload", "upstream": up}
        ],
        "platform_flows": [
            {"id": "gql-depth", "uris": ["/graphql"],
             "plugins": {"graphql-depth-limit": {"max_depth": 2}}}
        ]
    }));
    let c = client();
    // larger than what a body-reading plugin can buffer and replay
    let upload = "x".repeat(70_000);
    let r = c
        .post(format!("{}/upload", gw.base))
        .body(upload.clone())
        .send()
        .unwrap();
    assert_eq!(r.status(), 200, "the flow does not cover /upload");
    let echoed: Value = r.json().unwrap();
    assert_eq!(echoed["body"].as_str().map(str::len), Some(upload.len()));

    let r = c
        .post(format!("{}/graphql", gw.base))
        .header("content-type", "application/json")
        .body(json!({"query": "{ a { b { c } } }"}).to_string())
        .send()
        .unwrap();
    assert_eq!(r.status(), 400, "where it applies, the flow reads the body");
}

/// Requests one connection serves: sends GETs one after the other until the
/// gateway closes it.
fn requests_per_connection(base: &str) -> usize {
    use std::io::{BufRead as _, Read as _, Write as _};
    let s = TcpStream::connect(base.trim_start_matches("http://")).unwrap();
    s.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
    let mut w = s.try_clone().unwrap();
    let mut r = BufReader::new(s);
    for served in 0..10 {
        if w.write_all(b"GET /get HTTP/1.1\r\nHost: x\r\n\r\n")
            .is_err()
        {
            return served;
        }
        let mut status = String::new();
        if r.read_line(&mut status).unwrap_or(0) == 0 {
            return served;
        }
        assert!(status.starts_with("HTTP/1.1 200"), "{status}");
        let (mut length, mut close) = (0usize, false);
        loop {
            let mut line = String::new();
            r.read_line(&mut line).unwrap();
            let line = line.trim_end().to_ascii_lowercase();
            if line.is_empty() {
                break;
            }
            if let Some(v) = line.strip_prefix("content-length:") {
                length = v.trim().parse().unwrap();
            }
            close |= line == "connection: close";
        }
        let mut body = vec![0; length];
        r.read_exact(&mut body).unwrap();
        if close {
            return served + 1;
        }
    }
    10
}

#[test]
fn keepalive_requests_is_the_number_of_requests_a_connection_serves() {
    let up = start_echo_upstream();
    for (limit, served) in [("1", 1), ("2", 2), ("3", 3)] {
        let gw = start_gateway_with(base_config(up), &["--keepalive-requests", limit]);
        assert_eq!(
            requests_per_connection(&gw.base),
            served,
            "--keepalive-requests {limit}"
        );
    }
}

/// A stand-in LLM: OpenAI chat completions, plain or streamed (SSE), with
/// 5 completion tokens and a prompt token per word. Each answer echoes the
/// body it received under `echo`.
fn start_fake_llm() -> u16 {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    thread::spawn(move || {
        for stream in listener.incoming().flatten() {
            thread::spawn(move || {
                let mut reader = BufReader::new(stream.try_clone().unwrap());
                let mut out = stream;
                let mut len = 0;
                let mut line = String::new();
                while reader.read_line(&mut line).unwrap_or(0) > 0 {
                    if line == "\r\n" {
                        break;
                    }
                    if let Some((k, v)) = line.split_once(':') {
                        if k.eq_ignore_ascii_case("content-length") {
                            len = v.trim().parse().unwrap_or(0);
                        }
                    }
                    line.clear();
                }
                let mut body = vec![0; len];
                reader.read_exact(&mut body).unwrap();
                let req: Value = serde_json::from_slice(&body).unwrap_or(Value::Null);
                let words: usize = req["messages"]
                    .as_array()
                    .into_iter()
                    .flatten()
                    .filter_map(|m| m["content"].as_str())
                    .map(|c| c.split_whitespace().count())
                    .sum();
                let usage = json!({"prompt_tokens": words, "completion_tokens": 5});
                if req["stream"] == json!(true) {
                    let mut events = String::new();
                    for w in ["one ", "two"] {
                        events.push_str(&format!(
                            "data: {}\n\n",
                            json!({"choices": [{"delta": {"content": w}}]})
                        ));
                    }
                    events.push_str(&format!(
                        "data: {}\n\n",
                        json!({"choices": [], "usage": usage})
                    ));
                    events.push_str("data: [DONE]\n\n");
                    let _ = write!(
                        out,
                        "HTTP/1.1 200 OK\r\ncontent-type: text/event-stream\r\nconnection: close\r\n\r\n{events}"
                    );
                } else {
                    let answer = json!({"choices": [{"message": {"content": "one two"}}],
                                        "usage": usage, "echo": req});
                    let _ = write!(
                        out,
                        "HTTP/1.1 200 OK\r\ncontent-type: application/json\r\ncontent-length: {}\r\nconnection: close\r\n\r\n{answer}",
                        answer.to_string().len()
                    );
                }
            });
        }
    });
    port
}

#[test]
fn ai_routes_call_the_provider_and_count_tokens() {
    let llm = start_fake_llm();
    let endpoint = format!("http://127.0.0.1:{llm}/v1/chat/completions");
    let gw = start_gateway(json!({
        "routes": [
            {"id": "chat", "uri": "/ai/chat",
             "plugins": {
                "ai-proxy": {"provider": "openai-compatible", "auth": {"header": {"Authorization": "Bearer k"}},
                             "override": {"endpoint": endpoint}},
                "ai-rate-limiting": {"limit": 10, "time_window": 60, "rejected_msg": "token budget spent"},
                "ai-prompt-decorator": {"prepend": [{"role": "system", "content": "be brief"}]},
                "ai-prompt-guard": {"deny_patterns": ["password"]}}}
        ]
    }));
    let c = client();
    let url = format!("{}/ai/chat", gw.base);
    let chat = |content: &str, stream: bool| {
        c.post(&url)
            .header("content-type", "application/json")
            .body(
                json!({"model": "m", "stream": stream,
                         "messages": [{"role": "user", "content": content}]})
                .to_string(),
            )
            .send()
            .unwrap()
    };
    // plain: the decorated body reached the provider; 2 + 2 + 5 tokens
    let r = chat("hello there", false);
    assert_eq!(r.status(), 200);
    assert_eq!(
        r.headers()["x-ai-ratelimit-remaining-ai-proxy-openai-compatible"],
        "10"
    );
    let v: Value = r.json().unwrap();
    assert_eq!(
        v["echo"]["messages"][0],
        json!({"role": "system", "content": "be brief"})
    );
    // streamed: complete events as they come, chunked
    let r = chat("hi", true);
    assert_eq!(r.status(), 200);
    assert_eq!(r.headers()["content-type"], "text/event-stream");
    assert!(r.headers().get("content-length").is_none());
    assert_eq!(
        r.headers()["x-ai-ratelimit-remaining-ai-proxy-openai-compatible"],
        "1"
    );
    let text = r.text().unwrap();
    assert!(
        text.starts_with("data: {\"choices\":[{\"delta\":{\"content\":\"one \"}}]}\n\n"),
        "{text}"
    );
    assert!(text.ends_with("data: [DONE]\n\n"));
    // the budget is spent: refused before calling the provider
    let r = chat("hi", false);
    assert_eq!(r.status(), 503);
    assert_eq!(
        r.text().unwrap(),
        "{\"error_msg\":\"token budget spent\"}\n"
    );
    // the guard runs before the proxy
    assert_eq!(chat("my password", false).status(), 400);
    // tokens in the metrics
    let metrics = c.get(&gw.metrics).send().unwrap().text().unwrap();
    assert!(
        metrics.contains("fuseone_gw_llm_completion_tokens_total{model=\"m\",node=\"ai-proxy-openai-compatible\",provider=\"openai-compatible\",route=\"chat\"} 10"),
        "{metrics}"
    );
}

#[test]
fn ai_streams_are_chunked_on_kept_alive_connections() {
    let llm = start_fake_llm();
    let gw = start_gateway(json!({
        "routes": [{"id": "chat", "uri": "/ai/chat",
                    "plugins": {"ai-proxy": {"provider": "openai-compatible", "auth": {},
                        "override": {"endpoint": format!("http://127.0.0.1:{llm}/v1/chat/completions")}}}}]
    }));
    let addr = gw.base.trim_start_matches("http://");
    let mut conn = TcpStream::connect(addr).unwrap();
    conn.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
    let body = r#"{"stream":true,"messages":[{"role":"user","content":"hi"}]}"#;
    let request = format!(
        "POST /ai/chat HTTP/1.1\r\nHost: gw\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n{body}",
        body.len()
    );
    let mut reader = BufReader::new(conn.try_clone().unwrap());
    // twice on the same connection: each answer must end on its own
    for _ in 0..2 {
        conn.write_all(request.as_bytes()).unwrap();
        let mut head = String::new();
        loop {
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            if line == "\r\n" {
                break;
            }
            head.push_str(&line.to_ascii_lowercase());
        }
        assert!(head.starts_with("http/1.1 200"), "{head}");
        assert!(head.contains("transfer-encoding: chunked"), "{head}");
        let mut text = String::new();
        loop {
            let mut size = String::new();
            reader.read_line(&mut size).unwrap();
            let n = usize::from_str_radix(size.trim(), 16).unwrap();
            let mut chunk = vec![0; n + 2];
            reader.read_exact(&mut chunk).unwrap();
            if n == 0 {
                break;
            }
            text.push_str(std::str::from_utf8(&chunk[..n]).unwrap());
        }
        assert!(text.ends_with("data: [DONE]\n\n"), "{text}");
    }
}

/// h2c upstream for gRPC routes: answers each request with its headers as
/// JSON, the request body appended, and gRPC trailers.
fn start_h2c_upstream(rt: &tokio::runtime::Runtime) -> u16 {
    let listener = rt
        .block_on(tokio::net::TcpListener::bind("127.0.0.1:0"))
        .unwrap();
    let port = listener.local_addr().unwrap().port();
    rt.spawn(async move {
        loop {
            let (tcp, _) = listener.accept().await.unwrap();
            tokio::spawn(async move {
                let mut conn = h2::server::handshake(tcp).await.unwrap();
                while let Some(Ok((req, mut respond))) = conn.accept().await {
                    tokio::spawn(async move {
                        let mut headers = serde_json::Map::new();
                        headers.insert(
                            ":authority".into(),
                            json!(req.uri().authority().map(|a| a.to_string())),
                        );
                        headers.insert(":path".into(), json!(req.uri().path()));
                        for (k, v) in req.headers() {
                            headers.insert(k.to_string(), json!(v.to_str().unwrap()));
                        }
                        let mut body = req.into_body();
                        let mut received = Vec::new();
                        while let Some(chunk) = body.data().await {
                            let chunk = chunk.unwrap();
                            let _ = body.flow_control().release_capacity(chunk.len());
                            received.extend_from_slice(&chunk);
                        }
                        let resp = http::Response::builder()
                            .header("content-type", "application/grpc")
                            .body(())
                            .unwrap();
                        let mut send = respond.send_response(resp, false).unwrap();
                        let mut out = Value::Object(headers).to_string().into_bytes();
                        out.push(b'\n');
                        out.extend_from_slice(&received);
                        send.send_data(out.into(), false).unwrap();
                        let mut trailers = http::HeaderMap::new();
                        trailers.insert("grpc-status", "5".parse().unwrap());
                        trailers.insert("grpc-message", "not found".parse().unwrap());
                        send.send_trailers(trailers).unwrap();
                    });
                }
            });
        }
    });
    port
}

struct H2Answer {
    status: u16,
    headers: Value,
    body: Vec<u8>,
    trailers: Option<http::HeaderMap>,
}

/// One h2c (prior knowledge) request to the gateway.
fn h2c_call(
    rt: &tokio::runtime::Runtime,
    base: &str,
    path: &str,
    extra: &[(&str, &str)],
) -> H2Answer {
    let addr = base.trim_start_matches("http://").to_string();
    let (path, extra): (String, Vec<(String, String)>) = (
        path.to_string(),
        extra
            .iter()
            .map(|(k, v)| (k.to_string(), v.to_string()))
            .collect(),
    );
    rt.block_on(async move {
        let tcp = tokio::net::TcpStream::connect(&addr).await.unwrap();
        let (client, conn) = h2::client::handshake(tcp).await.unwrap();
        tokio::spawn(conn);
        let mut client = client.ready().await.unwrap();
        let mut req = http::Request::builder()
            .method("POST")
            .uri(format!("http://grpc.test{path}"))
            .header("content-type", "application/grpc+proto");
        for (k, v) in &extra {
            req = req.header(k.as_str(), v.as_str());
        }
        let (resp, mut send) = client.send_request(req.body(()).unwrap(), false).unwrap();
        send.send_data(bytes::Bytes::from_static(b"\0\0\0\0\x02hi"), true)
            .unwrap();
        let resp = tokio::time::timeout(Duration::from_secs(5), resp)
            .await
            .unwrap()
            .unwrap();
        let status = resp.status().as_u16();
        let mut body = resp.into_body();
        let mut data = Vec::new();
        while let Some(chunk) = body.data().await {
            let chunk = chunk.unwrap();
            let _ = body.flow_control().release_capacity(chunk.len());
            data.extend_from_slice(&chunk);
        }
        let trailers = body.trailers().await.unwrap();
        let text = String::from_utf8_lossy(&data);
        let headers = text
            .lines()
            .next()
            .and_then(|l| serde_json::from_str(l).ok())
            .unwrap_or(Value::Null);
        H2Answer {
            status,
            headers,
            body: data,
            trailers,
        }
    })
}

#[test]
fn proxies_grpc_over_h2c_with_trailers() {
    let rt = tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
        .unwrap();
    let up = start_h2c_upstream(&rt);
    let gw = start_gateway(json!({
        "routes": [
            {"id": "grpc", "uri": "/pkg.Svc/*",
             "upstream": {"scheme": "grpc", "nodes": {format!("127.0.0.1:{up}"): 1}},
             "plugins": {"proxy-rewrite": {"headers": {"set": {"x-env": "demo"}}}}},
            {"id": "open", "uri": "/get", "upstream": {"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}}}
        ]
    }));
    let answer = h2c_call(
        &rt,
        &gw.base,
        "/pkg.Svc/Get",
        &[("x-forwarded-for", "10.0.0.1")],
    );
    assert_eq!(answer.status, 200);
    let trailers = answer.trailers.expect("gRPC trailers relayed");
    assert_eq!(trailers["grpc-status"], "5");
    assert_eq!(trailers["grpc-message"], "not found");
    let h = &answer.headers;
    assert_eq!(h[":path"], "/pkg.Svc/Get");
    assert_eq!(
        h[":authority"], "grpc.test",
        "pass_host pass keeps the client's authority"
    );
    // as APISIX's @grpc_pass: its own content type and TE, the client's
    // forwarding headers untouched, none added
    assert_eq!(h["content-type"], "application/grpc");
    assert_eq!(h["te"], "trailers");
    assert_eq!(h["x-forwarded-for"], "10.0.0.1");
    assert!(h.get("x-real-ip").is_none(), "{h}");
    assert_eq!(h["x-env"], "demo", "plugins still change the request");
    assert!(
        answer.body.ends_with(b"\0\0\0\0\x02hi"),
        "request body relayed"
    );
    // HTTP/1.1 still served on the same port
    assert_eq!(
        client()
            .get(format!("{}/get", gw.base))
            .send()
            .unwrap()
            .status(),
        200
    );
}

/// A gRPC server answering every call with the message it got, and
/// `/t.Echo/Missing` with a trailers-only NOT_FOUND. Each call's path and
/// body go to the returned list.
type Calls = std::sync::Arc<std::sync::Mutex<Vec<(String, Vec<u8>)>>>;

fn start_grpc_echo_upstream(rt: &tokio::runtime::Runtime) -> (u16, Calls) {
    let listener = rt
        .block_on(tokio::net::TcpListener::bind("127.0.0.1:0"))
        .unwrap();
    let port = listener.local_addr().unwrap().port();
    let calls = std::sync::Arc::new(std::sync::Mutex::new(Vec::new()));
    let seen = calls.clone();
    rt.spawn(async move {
        loop {
            let (tcp, _) = listener.accept().await.unwrap();
            let seen = seen.clone();
            tokio::spawn(async move {
                let mut conn = h2::server::handshake(tcp).await.unwrap();
                while let Some(Ok((req, mut respond))) = conn.accept().await {
                    let seen = seen.clone();
                    tokio::spawn(async move {
                        let path = req.uri().path().to_string();
                        let mut body = req.into_body();
                        let mut received = Vec::new();
                        while let Some(chunk) = body.data().await {
                            let chunk = chunk.unwrap();
                            let _ = body.flow_control().release_capacity(chunk.len());
                            received.extend_from_slice(&chunk);
                        }
                        seen.lock().unwrap().push((path.clone(), received.clone()));
                        let resp =
                            http::Response::builder().header("content-type", "application/grpc");
                        if path.ends_with("/Missing") {
                            let resp = resp.header("grpc-status", "5").body(()).unwrap();
                            respond.send_response(resp, true).unwrap();
                            return;
                        }
                        let mut send = respond
                            .send_response(resp.body(()).unwrap(), false)
                            .unwrap();
                        let mut trailers = http::HeaderMap::new();
                        if path.ends_with("/Stream") {
                            // a server stream: the message three times, apart
                            for _ in 0..3 {
                                send.send_data(received.clone().into(), false).unwrap();
                                tokio::time::sleep(std::time::Duration::from_millis(300)).await;
                            }
                            trailers.insert("grpc-status", "7".parse().unwrap());
                            trailers.insert("grpc-message", "enough".parse().unwrap());
                        } else {
                            send.send_data(received.into(), false).unwrap();
                            trailers.insert("grpc-status", "0".parse().unwrap());
                        }
                        send.send_trailers(trailers).unwrap();
                    });
                }
            });
        }
    });
    (port, calls)
}

#[test]
fn grpc_transcode_turns_queries_and_json_into_grpc_calls() {
    let rt = tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
        .unwrap();
    let (up, calls) = start_grpc_echo_upstream(&rt);
    let proto = "syntax = \"proto3\"; package t;
        message Req { string name = 1; int32 n = 2; repeated string tags = 3; }
        service Echo { rpc Say(Req) returns (Req); rpc Missing(Req) returns (Req); }";
    let route = |id: &str, method: &str| {
        json!({"id": id, "uri": format!("/{id}"),
               "upstream": {"scheme": "grpc", "nodes": {format!("127.0.0.1:{up}"): 1}},
               "plugins": {"grpc-transcode": {"proto_id": "p", "service": "t.Echo", "method": method, "deadline": 1500}}})
    };
    let gw = start_gateway(json!({
        "protos": [{"id": "p", "content": proto}],
        "routes": [route("say", "Say"), route("missing", "Missing"), route("nope", "Nope")]
    }));
    let c = client();
    // a GET has no body: the gateway sends the message all the same, and the
    // connection stays usable
    for _ in 0..3 {
        let r = c
            .get(format!("{}/say?name=world&n=5&tags=a&tags=b", gw.base))
            .send()
            .unwrap();
        assert_eq!(r.status(), 200);
        assert_eq!(r.headers()["content-type"], "application/json");
        let v: Value = r.json().unwrap();
        assert_eq!(v, json!({"name": "world", "n": 5, "tags": ["a", "b"]}));
    }
    let (path, body) = calls.lock().unwrap()[0].clone();
    assert_eq!(path, "/t.Echo/Say");
    assert_eq!(&body[..5], &[0, 0, 0, 0, body.len() as u8 - 5]);
    let r = c
        .post(format!("{}/say", gw.base))
        .header("content-type", "application/json")
        .body(r#"{"name": "json", "n": "7"}"#)
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    assert_eq!(
        r.json::<Value>().unwrap(),
        json!({"name": "json", "n": 7, "tags": []})
    );
    let r = c
        .post(format!("{}/say", gw.base))
        .header("content-type", "application/json")
        .body(r#"{"name": 5}"#)
        .send()
        .unwrap();
    assert_eq!(r.status(), 400, "a number is no string");
    // a gRPC error status maps to HTTP
    assert_eq!(
        c.get(format!("{}/missing", gw.base))
            .send()
            .unwrap()
            .status(),
        404
    );
    assert_eq!(
        c.get(format!("{}/nope", gw.base)).send().unwrap().status(),
        503
    );
}

/// Decodes gRPC-Web text: base64 pieces, each padded on its own.
fn grpc_web_text(body: &[u8]) -> Vec<u8> {
    use base64::Engine;
    let mut out = Vec::new();
    let mut piece = Vec::new();
    for (i, &c) in body.iter().enumerate() {
        piece.push(c);
        let ends = c == b'=' && body.get(i + 1) != Some(&b'=');
        if ends || i + 1 == body.len() {
            out.extend(
                base64::engine::general_purpose::STANDARD
                    .decode(&piece)
                    .unwrap(),
            );
            piece.clear();
        }
    }
    out
}

fn grpc_web_trailer(status: &str, message: &str) -> Vec<u8> {
    let text = format!("grpc-status:{status}\r\ngrpc-message:{message}\r\n");
    [
        vec![0x80],
        (text.len() as u32).to_be_bytes().to_vec(),
        text.into_bytes(),
    ]
    .concat()
}

#[test]
fn grpc_web_calls_reach_grpc_services_and_stream_back() {
    use base64::Engine;
    use std::io::Read;
    let rt = tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
        .unwrap();
    let (up, calls) = start_grpc_echo_upstream(&rt);
    let upstream = json!({"scheme": "grpc", "nodes": {format!("127.0.0.1:{up}"): 1}});
    let gw = start_gateway(json!({"routes": [
        {"id": "web", "uri": "/web/*", "upstream": upstream, "plugins": {"grpc-web": {}}},
        {"id": "cors", "uri": "/cors/*", "upstream": upstream,
         "plugins": {"grpc-web": {"cors_allow_headers": "content-type,x-grpc-web,authorization"},
                     "cors": {"allow_origins": "https://app.example"}}}
    ]}));
    let c = client();
    let frame = [&[0u8, 0, 0, 0, 3][..], b"\x0a\x01x"].concat();
    let post = |path: &str, mime: &str, body: Vec<u8>| {
        c.post(format!("{}{path}", gw.base))
            .header("content-type", mime)
            .header("x-grpc-web", "1")
            .body(body)
            .send()
            .unwrap()
    };

    // binary: the message, then the trailers as a last frame; the connection
    // stays usable
    for _ in 0..2 {
        let r = post(
            "/web/t.Echo/Say",
            "application/grpc-web+proto",
            frame.clone(),
        );
        assert_eq!(r.status(), 200);
        assert_eq!(r.headers()["content-type"], "application/grpc-web+proto");
        assert_eq!(r.headers()["access-control-allow-origin"], "*");
        assert_eq!(
            r.headers()["access-control-expose-headers"],
            "grpc-message,grpc-status"
        );
        assert_eq!(
            r.bytes().unwrap().to_vec(),
            [frame.clone(), grpc_web_trailer("0", "")].concat()
        );
    }
    let (path, body) = calls.lock().unwrap()[0].clone();
    assert_eq!(path, "/t.Echo/Say", "the route's wildcard is the gRPC path");
    assert_eq!(body, frame);

    // text: base64 both ways
    let b64 = base64::engine::general_purpose::STANDARD.encode(&frame);
    let r = post(
        "/web/t.Echo/Say",
        "application/grpc-web-text",
        b64.into_bytes(),
    );
    assert_eq!(r.headers()["content-type"], "application/grpc-web-text");
    assert_eq!(
        grpc_web_text(&r.bytes().unwrap()),
        [frame.clone(), grpc_web_trailer("0", "")].concat()
    );

    // a server stream comes as it is sent, its status at the end
    let started = std::time::Instant::now();
    let mut r = post("/web/t.Echo/Stream", "application/grpc-web", frame.clone());
    let mut first = vec![0u8; frame.len()];
    r.read_exact(&mut first).unwrap();
    assert!(
        started.elapsed() < std::time::Duration::from_millis(500),
        "streamed"
    );
    let mut rest = Vec::new();
    r.read_to_end(&mut rest).unwrap();
    assert!(started.elapsed() >= std::time::Duration::from_millis(800));
    assert_eq!(
        [first, rest].concat(),
        [frame.repeat(3), grpc_web_trailer("7", "enough")].concat()
    );

    // a trailers-only answer: the status in the headers, no frame
    let r = post("/web/t.Echo/Missing", "application/grpc-web", frame.clone());
    assert_eq!(r.headers()["grpc-status"], "5");
    assert!(r.bytes().unwrap().is_empty());

    // what the plugin refuses
    let r = c
        .request(
            reqwest::Method::OPTIONS,
            format!("{}/web/t.Echo/Say", gw.base),
        )
        .send()
        .unwrap();
    assert_eq!(r.status(), 204);
    assert!(
        r.headers().get("content-type").is_none(),
        "a bare 204, as nginx's"
    );
    assert_eq!(r.headers()["access-control-allow-methods"], "POST");
    assert_eq!(
        r.headers()["access-control-allow-headers"],
        "content-type,x-grpc-web,x-user-agent"
    );
    assert_eq!(
        c.get(format!("{}/web/t.Echo/Say", gw.base))
            .send()
            .unwrap()
            .status(),
        405
    );
    assert_eq!(
        post("/web/t.Echo/Say", "application/grpc", frame.clone()).status(),
        400
    );
    assert_eq!(
        post("/web/t.Echo/Say", "application/grpc-web", Vec::new()).status(),
        400
    );
    assert_eq!(
        post(
            "/web/t.Echo/Say",
            "application/grpc-web-text",
            b"%%".to_vec()
        )
        .status(),
        400
    );

    // with cors, the allowed origin is cors'
    let r = c
        .post(format!("{}/cors/t.Echo/Say", gw.base))
        .header("content-type", "application/grpc-web")
        .header("origin", "https://app.example")
        .body(frame.clone())
        .send()
        .unwrap();
    assert_eq!(
        r.headers()["access-control-allow-origin"],
        "https://app.example"
    );
    assert_eq!(
        r.headers()["access-control-expose-headers"],
        "grpc-message,grpc-status"
    );
}

#[test]
fn grpc_routes_are_mirrored_over_http2() {
    use base64::Engine;
    let rt = tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
        .unwrap();
    let (up, _) = start_grpc_echo_upstream(&rt);
    let (shadow, copies) = start_grpc_echo_upstream(&rt);
    let upstream = json!({"scheme": "grpc", "nodes": {format!("127.0.0.1:{up}"): 1}});
    let mirror = json!({"host": format!("grpc://127.0.0.1:{shadow}")});
    let http = start_echo_upstream();
    let gw = start_gateway(json!({"routes": [
        {"id": "web", "uri": "/web/*", "upstream": upstream,
         "plugins": {"grpc-web": {}, "proxy-mirror": mirror}},
        {"id": "http-to-grpc", "uri": "/plain", "plugins": {"proxy-mirror": mirror},
         "upstream": {"nodes": {format!("127.0.0.1:{http}"): 1}}},
        {"id": "grpc-to-http", "uri": "/http-mirror/*", "upstream": upstream,
         "plugins": {"grpc-web": {}, "proxy-mirror": {"host": format!("http://127.0.0.1:{http}")}}}
    ]}));
    let c = client();
    let frame = [&[0u8, 0, 0, 0, 3][..], b"\x0a\x01x"].concat();
    let text = base64::engine::general_purpose::STANDARD.encode(&frame);
    let r = c
        .post(format!("{}/web/t.Echo/Say?q=1", gw.base))
        .header("content-type", "application/grpc-web-text")
        .body(text.clone())
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    // the copy is the gRPC call: its path and its decoded body
    let deadline = std::time::Instant::now() + std::time::Duration::from_secs(5);
    while copies.lock().unwrap().is_empty() && std::time::Instant::now() < deadline {
        std::thread::sleep(std::time::Duration::from_millis(20));
    }
    assert_eq!(
        copies.lock().unwrap().clone(),
        vec![("/t.Echo/Say".to_string(), frame.clone())]
    );

    // a gRPC host cannot mirror an HTTP route (nor an HTTP host a gRPC
    // route, as nginx's proxy_pass and grpc_pass): the request is served,
    // no copy is sent
    assert_eq!(
        c.get(format!("{}/plain", gw.base)).send().unwrap().status(),
        200
    );
    let r = c
        .post(format!("{}/http-mirror/t.Echo/Say", gw.base))
        .header("content-type", "application/grpc-web-text")
        .body(text)
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    std::thread::sleep(std::time::Duration::from_millis(300));
    assert_eq!(copies.lock().unwrap().len(), 1);
}

/// TCP upstream that answers each chunk it reads with `<tag>:<chunk>`.
fn start_tcp_echo(tag: &'static str) -> u16 {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    thread::spawn(move || {
        for stream in listener.incoming().flatten() {
            thread::spawn(move || {
                let mut s = stream;
                let mut buf = [0u8; 4096];
                while let Ok(n) = s.read(&mut buf) {
                    if n == 0 {
                        break;
                    }
                    let mut out = format!("{tag}:").into_bytes();
                    out.extend_from_slice(&buf[..n]);
                    if s.write_all(&out).is_err() {
                        break;
                    }
                }
            });
        }
    });
    port
}

/// A TCP connection to the gateway's stream port.
struct StreamConn(BufReader<TcpStream>);

impl StreamConn {
    fn open(port: u16) -> Result<Self, String> {
        let s = TcpStream::connect(("127.0.0.1", port)).map_err(|e| e.to_string())?;
        s.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
        Ok(StreamConn(BufReader::new(s)))
    }

    /// Sends a line and reads the answer; `Err("closed")` when the gateway
    /// closed the connection instead.
    fn call(&mut self, msg: &str) -> Result<String, String> {
        self.0
            .get_mut()
            .write_all(format!("{msg}\n").as_bytes())
            .map_err(|e| e.to_string())?;
        let mut line = String::new();
        match self.0.read_line(&mut line) {
            Ok(0) => Err("closed".into()),
            Ok(_) => Ok(line.trim_end().to_string()),
            Err(e) if e.kind() == std::io::ErrorKind::ConnectionReset => Err("closed".into()),
            Err(e) => Err(e.to_string()),
        }
    }
}

fn stream_call(port: u16, msg: &str) -> Result<String, String> {
    StreamConn::open(port)?.call(msg)
}

fn eventually(what: &str, mut ok: impl FnMut() -> bool) {
    let deadline = Instant::now() + Duration::from_secs(10);
    while !ok() {
        assert!(Instant::now() < deadline, "timed out waiting: {what}");
        thread::sleep(Duration::from_millis(50));
    }
}

#[test]
fn stream_routes_open_their_ports_and_proxy_tcp() {
    let (a, b) = (start_tcp_echo("a"), start_tcp_echo("b"));
    let (p1, p2, p3, outside, fixed) = (
        free_port(),
        free_port(),
        free_port(),
        free_port(),
        free_port(),
    );
    let up = |p: u16| json!({"nodes": {format!("127.0.0.1:{p}"): 1}});
    let mut config = json!({
        "upstreams": [{"id": "ub", "nodes": {format!("127.0.0.1:{b}"): 1}}],
        "stream_routes": [
            {"id": "s1", "server_port": p1, "upstream": up(a)},
            {"id": "deny", "server_port": p2, "upstream": up(a),
             "plugins": {"ip-restriction": {"blacklist": ["127.0.0.0/8"]}}},
            {"id": "far", "server_port": outside, "upstream": up(a)},
            {"id": "any", "upstream_id": "ub"}
        ]
    });
    let gw = start_gateway_with(
        config.clone(),
        &[
            "--stream-ports",
            &format!("{p1},{p2},{p3}"),
            "--stream-bind",
            "127.0.0.1",
            "--stream-listen",
            &format!("127.0.0.1:{fixed}"),
        ],
    );
    eventually("port of s1 opens", || {
        stream_call(p1, "hi").as_deref() == Ok("a:hi")
    });
    // the same connection carries further bytes
    let mut held = StreamConn::open(p1).unwrap();
    assert_eq!(held.call("one").unwrap(), "a:one");
    assert_eq!(held.call("two").unwrap(), "a:two");
    assert_eq!(stream_call(p2, "x"), Err("closed".into()), "ip-restriction");
    // a route that names no port takes the fixed listener's connections
    assert_eq!(stream_call(fixed, "x").unwrap(), "b:x");
    assert!(
        TcpStream::connect(("127.0.0.1", outside)).is_err(),
        "ports outside --stream-ports stay closed"
    );

    // s1 goes, s3 comes with a connection limit: p1 closes, p3 opens, and
    // the connection already on p1 keeps going
    config["stream_routes"][0] = json!({"id": "s3", "server_port": p3, "upstream_id": "ub",
        "plugins": {"limit-conn": {"conn": 1, "burst": 0, "default_conn_delay": 0.1,
                                   "key": "remote_addr"}}});
    write_config(&gw.config, &config);
    eventually("p1 closes", || {
        TcpStream::connect(("127.0.0.1", p1)).is_err()
    });
    assert_eq!(held.call("three").unwrap(), "a:three");
    eventually("port of s3 opens", || {
        stream_call(p3, "hi").as_deref() == Ok("b:hi")
    });
    // the probe's count goes once its connection is torn down
    let mut first = None;
    eventually("a first connection", || {
        let mut c = StreamConn::open(p3).unwrap();
        let ok = c.call("1").as_deref() == Ok("b:1");
        first = ok.then_some(c);
        ok
    });
    assert_eq!(stream_call(p3, "2"), Err("closed".into()), "over conn");
    drop(first);
    eventually("the count is released", || {
        stream_call(p3, "3").as_deref() == Ok("b:3")
    });

    // connections are counted when they end
    eventually("connections counted", || {
        let text = client().get(&gw.metrics).send().unwrap().text().unwrap();
        text.contains(r#"fuseone_gw_stream_connections_total{result="refused",route="deny"} 1"#)
            && text.contains(r#"fuseone_gw_stream_connections_total{result="proxied",route="s1"} "#)
    });
}

#[test]
fn stream_routes_retry_nodes_and_speak_tls_upstream() {
    let echo = start_tcp_echo("e");
    let backend = start_tls_upstream("X25519MLKEM768");
    let dead = free_port();
    let (retry, tls, tls_verified) = (free_port(), free_port(), free_port());
    let tls_up = |verify: bool| {
        json!({"scheme": "tls", "tls": {"verify": verify},
               "nodes": {format!("127.0.0.1:{backend}"): 1}})
    };
    let gw = start_gateway_with(
        json!({"stream_routes": [
            {"id": "retry", "server_port": retry,
             "upstream": {"nodes": [{"host": "127.0.0.1", "port": dead, "weight": 1},
                                    {"host": "127.0.0.1", "port": echo, "weight": 1}],
                          "timeout": {"connect": 1, "send": 5, "read": 5}}},
            {"id": "tls", "server_port": tls, "upstream": tls_up(false)},
            {"id": "tls-verified", "server_port": tls_verified, "upstream": tls_up(true)}
        ]}),
        &[
            "--stream-ports",
            &format!("{retry},{tls},{tls_verified}"),
            "--stream-bind",
            "127.0.0.1",
        ],
    );
    eventually("ports open", || {
        [retry, tls, tls_verified]
            .iter()
            .all(|p| TcpStream::connect(("127.0.0.1", *p)).is_ok())
    });
    // whichever node comes first, the connection reaches the live one
    for i in 0..4 {
        assert_eq!(
            stream_call(retry, &i.to_string()).unwrap(),
            format!("e:{i}")
        );
    }
    // the gateway speaks TLS to the node; the client speaks plain HTTP
    let mut c = StreamConn::open(tls).unwrap();
    assert_eq!(
        c.call("GET / HTTP/1.1\r\nHost: backend.test\r\n\r")
            .unwrap(),
        "HTTP/1.1 200 OK"
    );
    let mut rest = String::new();
    let _ = c.0.read_to_string(&mut rest);
    assert!(rest.contains("X25519MLKEM768"), "{rest}");
    // a self-signed node fails verification: the connection is closed
    assert_eq!(
        stream_call(tls_verified, "GET / HTTP/1.1\r\n\r"),
        Err("closed".into())
    );
    drop(gw);
}

/// A TLS client connection to a stream port: the name in the certificate
/// the client got, and the connection.
fn stream_tls(
    port: u16,
    sni: &str,
) -> Result<(String, openssl::ssl::SslStream<TcpStream>), String> {
    stream_tls_as(port, sni, None)
}

/// As stream_tls, with a client certificate (certificate and key).
fn stream_tls_as(
    port: u16,
    sni: &str,
    client: Option<&Pair>,
) -> Result<(String, openssl::ssl::SslStream<TcpStream>), String> {
    use openssl::ssl::{SslConnector, SslMethod, SslVerifyMode};
    let tcp = TcpStream::connect(("127.0.0.1", port)).map_err(|e| e.to_string())?;
    tcp.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
    let mut b = SslConnector::builder(SslMethod::tls()).unwrap();
    b.set_verify(SslVerifyMode::NONE);
    if let Some((cert, key)) = client {
        b.set_certificate(&openssl::x509::X509::from_pem(cert.as_bytes()).unwrap())
            .unwrap();
        b.set_private_key(&openssl::pkey::PKey::private_key_from_pem(key.as_bytes()).unwrap())
            .unwrap();
    }
    let s = b
        .build()
        .configure()
        .unwrap()
        .verify_hostname(false)
        .use_server_name_indication(!sni.is_empty())
        .connect(if sni.is_empty() { "none" } else { sni }, tcp)
        .map_err(|e| e.to_string())?;
    let name = s
        .ssl()
        .peer_certificate()
        .and_then(|c| c.subject_alt_names())
        .and_then(|names| names.iter().find_map(|n| n.dnsname().map(str::to_string)))
        .unwrap_or_default();
    Ok((name, s))
}

fn try_tls_line(s: &mut openssl::ssl::SslStream<TcpStream>, msg: &str) -> std::io::Result<String> {
    s.write_all(format!("{msg}\n").as_bytes())?;
    let mut out = Vec::new();
    let mut byte = [0u8; 1];
    while s.read_exact(&mut byte).is_ok() && byte[0] != b'\n' {
        out.push(byte[0]);
    }
    Ok(String::from_utf8(out).unwrap())
}

fn tls_line(s: &mut openssl::ssl::SslStream<TcpStream>, msg: &str) -> String {
    try_tls_line(s, msg).unwrap()
}

#[test]
fn stream_ports_terminate_or_pass_tls_through_by_server_name() {
    let echo = |tag| json!({"nodes": {format!("127.0.0.1:{}", start_tcp_echo(tag)): 1}});
    let backend = json!({"nodes": {format!("127.0.0.1:{}", start_tls_upstream("X25519")): 1}});
    let certs = tempfile::tempdir().unwrap();
    write_cert(certs.path(), "db", &["db.test"]);
    let (tls, pass, mixed) = (free_port(), free_port(), free_port());
    let gw = start_gateway_with(
        json!({"stream_routes": [
            {"id": "tls-db", "server_port": tls, "sni": "db.test", "upstream": echo("db")},
            {"id": "tls-other", "server_port": tls, "upstream": echo("other")},
            {"id": "pass", "server_port": pass, "sni": "backend.test", "upstream": backend},
            {"id": "mixed-pass", "server_port": mixed, "snis": ["backend.test"],
             "tls_passthrough": true, "upstream": backend},
            {"id": "mixed-db", "server_port": mixed, "sni": "*.test", "upstream": echo("mixed")}
        ]}),
        &[
            "--tls-cert-dir",
            certs.path().to_str().unwrap(),
            "--stream-ports",
            &format!("{tls},{pass},{mixed}"),
            "--stream-tls-ports",
            &format!("{tls},{mixed}"),
            "--stream-passthrough-ports",
            &format!("{pass},{mixed}"),
            "--stream-bind",
            "127.0.0.1",
            "--tls-fallback-sni",
            "db.test",
        ],
    );
    eventually("ports open", || {
        [tls, pass, mixed]
            .iter()
            .all(|p| TcpStream::connect(("127.0.0.1", *p)).is_ok())
    });

    // terminated: the gateway's certificate, decrypted bytes upstream, the
    // route chosen by the server name
    let (name, mut s) = stream_tls(tls, "db.test").unwrap();
    assert_eq!(name, "db.test");
    assert_eq!(tls_line(&mut s, "hi"), "db:hi");
    assert!(stream_tls(tls, "nobody.test").is_err(), "no certificate");
    // no server name: the fallback's certificate and route, as APISIX
    let (name, mut s) = stream_tls(tls, "").unwrap();
    assert_eq!(name, "db.test");
    assert_eq!(tls_line(&mut s, "fb"), "db:fb");
    assert_eq!(stream_call(tls, "plain"), Err("closed".into()), "not TLS");

    // passed through: the backend's own certificate and answer
    let (name, mut s) = stream_tls(pass, "backend.test").unwrap();
    assert_eq!(name, "backend.test");
    s.write_all(b"GET / HTTP/1.1\r\nHost: backend.test\r\n\r\n")
        .unwrap();
    let mut answer = String::new();
    let _ = s.read_to_string(&mut answer);
    assert!(answer.starts_with("HTTP/1.1 200 OK"), "{answer}");

    // both on one port, as each route says
    let (name, _) = stream_tls(mixed, "backend.test").unwrap();
    assert_eq!(name, "backend.test");
    let (name, mut s) = stream_tls(mixed, "db.test").unwrap();
    assert_eq!(name, "db.test");
    assert_eq!(tls_line(&mut s, "x"), "mixed:x");
    drop(gw);
}

#[test]
fn stream_tls_ports_check_client_certificates_in_the_handshake() {
    let ca = testcert::ca("Test CA");
    let (cert, key) = self_signed(&["db.test"]);
    let echo = json!({"nodes": {format!("127.0.0.1:{}", start_tcp_echo("db")): 1}});
    let port = free_port();
    let gw = start_gateway_with(
        json!({
            "ssls": [{"id": "db", "snis": ["db.test"], "cert": cert, "key": key,
                      // the stream proxy checks in the handshake, URIs or not
                      "client": {"ca": ca.0, "skip_mtls_uri_regex": ["^/"]}}],
            "stream_routes": [{"id": "db", "server_port": port, "upstream": echo}]
        }),
        &[
            "--stream-ports",
            &port.to_string(),
            "--stream-tls-ports",
            &port.to_string(),
            "--stream-bind",
            "127.0.0.1",
        ],
    );
    eventually("port open", || {
        TcpStream::connect(("127.0.0.1", port)).is_ok()
    });
    let alice = testcert::client("alice", &ca, 30, 1);
    let (_, mut s) = stream_tls_as(port, "db.test", Some(&alice)).unwrap();
    assert_eq!(tls_line(&mut s, "hi"), "db:hi");
    let other = testcert::client("mallory", &testcert::ca("Other CA"), 30, 2);
    for client in [None, Some(&other)] {
        // The refusal may reach a TLS 1.3 client on its first write or read.
        let answer = stream_tls_as(port, "db.test", client)
            .and_then(|(_, mut s)| try_tls_line(&mut s, "hi").map_err(|e| e.to_string()));
        assert!(
            answer.as_deref().unwrap_or_default().is_empty(),
            "{answer:?}"
        );
    }
    drop(gw);
}

/// A UDP upstream: answers each datagram with "<tag>:<sender port>:<data>",
/// twice when the data starts with "2x".
fn start_udp_echo(tag: &'static str) -> u16 {
    let sock = std::net::UdpSocket::bind("127.0.0.1:0").unwrap();
    let port = sock.local_addr().unwrap().port();
    thread::spawn(move || {
        let mut buf = [0u8; 65536];
        while let Ok((n, from)) = sock.recv_from(&mut buf) {
            let data = String::from_utf8_lossy(&buf[..n]).to_string();
            let out = format!("{tag}:{}:{data}", from.port());
            for _ in 0..if data.starts_with("2x") { 2 } else { 1 } {
                let _ = sock.send_to(out.as_bytes(), from);
            }
        }
    });
    port
}

/// A UDP client of the gateway's stream port at `ip`.
struct UdpConn(std::net::UdpSocket);

impl UdpConn {
    fn open(ip: &str, port: u16) -> Self {
        let s = std::net::UdpSocket::bind("127.0.0.1:0").unwrap();
        s.connect((ip, port)).unwrap();
        s.set_read_timeout(Some(Duration::from_millis(700)))
            .unwrap();
        UdpConn(s)
    }

    /// Sends a datagram and reads the answer: `Err("silent")` when none
    /// comes, `Err("refused")` when the port is closed.
    fn call(&self, msg: &str) -> Result<String, String> {
        self.0.send(msg.as_bytes()).map_err(|e| e.to_string())?;
        self.recv()
    }

    fn recv(&self) -> Result<String, String> {
        let mut buf = [0u8; 65536];
        match self.0.recv(&mut buf) {
            Ok(n) => Ok(String::from_utf8_lossy(&buf[..n]).to_string()),
            Err(e) if e.kind() == std::io::ErrorKind::ConnectionRefused => Err("refused".into()),
            Err(e)
                if matches!(
                    e.kind(),
                    std::io::ErrorKind::WouldBlock | std::io::ErrorKind::TimedOut
                ) =>
            {
                Err("silent".into())
            }
            Err(e) => Err(e.to_string()),
        }
    }
}

/// The answer's tag and data, without the port the upstream saw.
fn udp_body(answer: &str) -> String {
    let mut parts = answer.splitn(3, ':');
    let tag = parts.next().unwrap_or_default();
    let _port = parts.next();
    format!("{tag}:{}", parts.next().unwrap_or_default())
}

/// The port the upstream saw the datagram come from.
fn udp_source(answer: &str) -> String {
    answer.split(':').nth(1).unwrap_or_default().to_string()
}

#[test]
fn stream_udp_ports_proxy_datagrams_by_client_session() {
    let (a, b) = (start_udp_echo("a"), start_udp_echo("b"));
    let (p1, p2, p3, p4, fixed) = (
        free_port(),
        free_port(),
        free_port(),
        free_port(),
        free_port(),
    );
    let up = |p: u16| json!({"scheme": "udp", "nodes": {format!("127.0.0.1:{p}"): 1}});
    let mut config = json!({
        "stream_routes": [
            // the gateway listens on any address: replies come from the one
            // the client sent to, and server_addr sees it
            {"id": "u2", "server_port": p1, "server_addr": "127.0.0.2", "upstream": up(b)},
            {"id": "u1", "server_port": p1, "upstream": up(a)},
            {"id": "deny", "server_port": p2, "upstream": up(a),
             "plugins": {"ip-restriction": {"blacklist": ["127.0.0.0/8"]}}},
            {"id": "tls", "server_port": p3,
             "upstream": {"scheme": "tls", "nodes": {format!("127.0.0.1:{a}"): 1}}},
            {"id": "idle", "server_port": p4,
             "upstream": {"nodes": {format!("127.0.0.1:{a}"): 1},
                          "timeout": {"connect": 1, "send": 1, "read": 1}}},
            {"id": "any", "upstream": up(b)}
        ]
    });
    let gw = start_gateway_with(
        config.clone(),
        &[
            "--stream-udp-ports",
            &format!("{p1},{p2},{p3},{p4}"),
            "--stream-udp-listen",
            &format!("127.0.0.1:{fixed}"),
        ],
    );
    let c = UdpConn::open("127.0.0.1", p1);
    eventually("port of u1 opens", || {
        c.call("hi").map(|r| udp_body(&r)).as_deref() == Ok("a:hi")
    });
    // a client's datagrams are one session: one upstream socket
    let first = c.call("one").unwrap();
    let second = c.call("two").unwrap();
    assert_eq!(udp_body(&second), "a:two");
    assert_eq!(udp_source(&first), udp_source(&second));
    // another client, another session
    let other = UdpConn::open("127.0.0.1", p1).call("x").unwrap();
    assert_ne!(udp_source(&other), udp_source(&first));
    // an upstream may answer one datagram many times
    assert_eq!(udp_body(&c.call("2x").unwrap()), "a:2x");
    assert_eq!(udp_body(&c.recv().unwrap()), "a:2x");
    // sent to 127.0.0.2: routed by it, answered from it
    let to2 = UdpConn::open("127.0.0.2", p1);
    assert_eq!(udp_body(&to2.call("y").unwrap()), "b:y");

    assert_eq!(
        UdpConn::open("127.0.0.1", p2).call("x"),
        Err("silent".into())
    );
    assert_eq!(
        UdpConn::open("127.0.0.1", p3).call("x"),
        Err("silent".into()),
        "no TLS over UDP"
    );
    // a route that names no port takes the fixed listener's datagrams
    assert_eq!(
        udp_body(&UdpConn::open("127.0.0.1", fixed).call("f").unwrap()),
        "b:f"
    );

    // the session ends after the upstream's timeout without traffic
    let i = UdpConn::open("127.0.0.1", p4);
    let before = i.call("1").unwrap();
    assert_eq!(udp_source(&i.call("2").unwrap()), udp_source(&before));
    thread::sleep(Duration::from_millis(1500));
    assert_ne!(udp_source(&i.call("3").unwrap()), udp_source(&before));

    // u1 and u2 go: p1 closes
    config["stream_routes"] = json!([config["stream_routes"][2].clone()]);
    write_config(&gw.config, &config);
    eventually("p1 closes", || c.call("z") == Err("refused".into()));

    // sessions are counted when they end
    eventually("sessions counted", || {
        let text = client().get(&gw.metrics).send().unwrap().text().unwrap();
        text.contains(r#"fuseone_gw_stream_connections_total{result="refused",route="deny"} 1"#)
            && text.contains(r#"fuseone_gw_stream_connections_total{result="error",route="tls"} 1"#)
            && text
                .contains(r#"fuseone_gw_stream_connections_total{result="proxied",route="idle"} "#)
    });
}

/// An MQTT CONNECT packet (3.1.1 or 5, with no properties).
fn mqtt_connect(level: u8, client_id: &str) -> Vec<u8> {
    let mut body = vec![0, 4];
    body.extend_from_slice(b"MQTT");
    body.extend_from_slice(&[level, 0x02, 0, 60]);
    if level == 5 {
        body.push(0);
    }
    body.extend_from_slice(&(client_id.len() as u16).to_be_bytes());
    body.extend_from_slice(client_id.as_bytes());
    let mut p = vec![0x10, body.len() as u8];
    p.extend(body);
    p
}

/// Sends `packet` on a new connection to `port`: the tag of the echo that
/// answered, or "closed".
fn mqtt_call(port: u16, packet: &[u8]) -> String {
    let mut s = TcpStream::connect(("127.0.0.1", port)).unwrap();
    s.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
    if s.write_all(packet).is_err() {
        return "closed".into();
    }
    let mut buf = [0u8; 2];
    match s.read_exact(&mut buf) {
        Ok(()) => String::from_utf8_lossy(&buf[..1]).into(),
        Err(_) => "closed".into(),
    }
}

#[test]
fn mqtt_proxy_sends_each_client_to_its_broker() {
    let (a, b) = (start_tcp_echo("a"), start_tcp_echo("b"));
    let (p1, p2) = (free_port(), free_port());
    let brokers = json!({"type": "chash", "hash_on": "vars", "key": "mqtt_client_id",
        "nodes": {format!("127.0.0.1:{a}"): 1, format!("127.0.0.1:{b}"): 1}});
    let gw = start_gateway_with(
        json!({"stream_routes": [
            {"id": "mqtt", "server_port": p1, "upstream": brokers,
             "plugins": {"mqtt-proxy": {"protocol_level": 4}}},
            {"id": "deny", "server_port": p2, "upstream": brokers,
             "plugins": {"mqtt-proxy": {"protocol_level": 4},
                         "ip-restriction": {"blacklist": ["127.0.0.0/8"]}}}
        ]}),
        &["--stream-ports", &format!("{p1},{p2}")],
    );
    eventually("port of mqtt opens", || {
        TcpStream::connect(("127.0.0.1", p1)).is_ok()
    });
    // each client id keeps its broker; the ids spread over both. How evenly
    // depends on the brokers' ports (resty.chash's chained CRC32 points can
    // give one node most of the ring), so ids are tried until both answered
    let mut seen = std::collections::HashSet::new();
    for i in 0..200 {
        let id = format!("sensor-{i}");
        let first = mqtt_call(p1, &mqtt_connect(4, &id));
        assert!(first == "a" || first == "b", "{id}: {first}");
        for _ in 0..3 {
            assert_eq!(mqtt_call(p1, &mqtt_connect(4, &id)), first, "{id}");
        }
        seen.insert(first);
        if seen.len() == 2 && i >= 11 {
            break;
        }
    }
    assert_eq!(seen.len(), 2, "both brokers get clients");
    // no client id: the client's address is hashed, so one broker
    let anonymous = mqtt_call(p1, &mqtt_connect(4, ""));
    for _ in 0..3 {
        assert_eq!(mqtt_call(p1, &mqtt_connect(4, "")), anonymous);
    }
    // another protocol level, or not MQTT at all: closed
    assert_eq!(mqtt_call(p1, &mqtt_connect(5, "sensor-1")), "closed");
    assert_eq!(mqtt_call(p1, b"GET / HTTP/1.1\r\n\r\n"), "closed");
    // a refused client is closed without its CONNECT being waited for
    let started = Instant::now();
    let mut s = TcpStream::connect(("127.0.0.1", p2)).unwrap();
    s.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
    assert!(matches!(s.read(&mut [0u8; 1]), Ok(0) | Err(_)));
    assert!(started.elapsed() < Duration::from_secs(2));

    eventually("refusals counted", || {
        let text = client().get(&gw.metrics).send().unwrap().text().unwrap();
        // the readiness probes, which send nothing, are refused too
        text.contains(r#"fuseone_gw_stream_connections_total{result="refused",route="mqtt"} "#)
            && text
                .contains(r#"fuseone_gw_stream_connections_total{result="refused",route="deny"} 1"#)
    });
}

/// A syslog server on UDP: the datagrams it got.
fn start_syslog_udp() -> (u16, std::sync::Arc<std::sync::Mutex<Vec<String>>>) {
    let sock = std::net::UdpSocket::bind("127.0.0.1:0").unwrap();
    let port = sock.local_addr().unwrap().port();
    let seen = std::sync::Arc::new(std::sync::Mutex::new(Vec::new()));
    let kept = seen.clone();
    thread::spawn(move || {
        let mut buf = [0u8; 65536];
        while let Ok(n) = sock.recv(&mut buf) {
            let text = String::from_utf8_lossy(&buf[..n]).into_owned();
            kept.lock().unwrap().push(text);
        }
    });
    (port, seen)
}

/// The JSON of a syslog line, checking its RFC 5424 header (`host`).
fn syslog_entry(line: &str, host: &str) -> Value {
    let rest = line.strip_prefix("<46>1 ").expect(line);
    let mut parts = rest.splitn(7, ' ');
    let time = parts.next().unwrap();
    assert!(time.len() == 24 && time.ends_with('Z'), "{line}");
    assert_eq!(parts.next(), Some(host), "{line}");
    assert_eq!(parts.next(), Some("apisix"), "{line}");
    assert!(parts.next().unwrap().parse::<u32>().is_ok(), "{line}");
    assert_eq!(
        (parts.next(), parts.next()),
        (Some("-"), Some("-")),
        "{line}"
    );
    let json = parts.next().unwrap();
    assert!(json.ends_with('\n'), "{line}");
    serde_json::from_str(json.trim_end()).unwrap()
}

#[test]
fn stream_traffic_split_and_syslog() {
    let (a, b) = (start_tcp_echo("a"), start_tcp_echo("b"));
    let (sys, lines) = start_syslog_udp();
    let (p1, p2, p3) = (free_port(), free_port(), free_port());
    let up = |p: u16| json!({"nodes": {format!("127.0.0.1:{p}"): 1}});
    let syslog = json!({"host": "127.0.0.1", "port": sys, "sock_type": "udp",
        "flush_limit": 1, "batch_max_size": 1,
        "log_format": {"status": "$status", "up": "$upstream_addr", "in": "$bytes_received",
                       "out": "$bytes_sent", "proto": "$protocol", "host": "$host"}});
    let _gw = start_gateway_with(
        json!({"stream_routes": [
            {"id": "split", "server_port": p1, "upstream": up(a),
             "plugins": {"traffic-split": {"rules": [{"weighted_upstreams": [
                    {"upstream": up(b), "weight": 1}, {"weight": 1}]}]},
                 "syslog": syslog}},
            {"id": "deny", "server_port": p2, "upstream": up(a),
             "plugins": {"ip-restriction": {"blacklist": ["127.0.0.0/8"]}, "syslog": syslog}},
            {"id": "match", "server_port": p3, "upstream": up(a),
             "plugins": {"traffic-split": {"rules": [
                {"match": [{"vars": [["remote_addr", "==", "10.9.9.9"]]}],
                 "weighted_upstreams": [{"upstream": up(b)}]}]}}}
        ]}),
        &["--stream-ports", &format!("{p1},{p2},{p3}")],
    );
    eventually("port of split opens", || {
        TcpStream::connect(("127.0.0.1", p1)).is_ok()
    });
    // the weights alternate the upstreams by connection
    let tags: Vec<String> = (0..6).map(|_| stream_call(p1, "hi").unwrap()).collect();
    assert!(tags.contains(&"a:hi".to_string()), "{tags:?}");
    assert!(tags.contains(&"b:hi".to_string()), "{tags:?}");
    // a rule that does not match keeps the route's upstream
    eventually("port of match opens", || {
        stream_call(p3, "x").as_deref() == Ok("a:x")
    });
    assert_eq!(stream_call(p2, "x"), Err("closed".into()));

    // each connection is logged when it ends
    eventually("connections logged", || {
        let lines = lines.lock().unwrap();
        // a datagram holds the lines buffered together
        let entries: Vec<Value> = lines
            .iter()
            .flat_map(|d| d.split_inclusive('\n'))
            .map(|l| syslog_entry(l, "-"))
            .collect();
        let served = entries.iter().any(|e| {
            e["route_id"] == "split"
                && e["status"] == "200"
                && e["in"] == "3"
                && e["out"] == "5"
                && e["proto"] == "TCP"
                && [a, b].iter().any(|p| e["up"] == format!("127.0.0.1:{p}"))
                && e.get("host").is_none()
        });
        let refused = entries
            .iter()
            .any(|e| e["route_id"] == "deny" && e["status"] == "001" && e.get("up").is_none());
        served && refused
    });
}

#[test]
fn syslog_sends_http_entries() {
    let upstream = start_echo_upstream();
    let (sys, lines) = start_syslog_udp();
    let gw = start_gateway(json!({"routes": [{
        "id": "r1", "uri": "/get",
        "upstream": {"nodes": {format!("127.0.0.1:{upstream}"): 1}},
        "plugins": {"syslog": {"host": "127.0.0.1", "port": sys, "sock_type": "udp",
                               "flush_limit": 1, "batch_max_size": 1}}
    }]}));
    let r = client()
        .get(format!("{}/get?x=1", gw.base))
        .header("host", "api.test")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    eventually("the request logged", || !lines.lock().unwrap().is_empty());
    let first = lines.lock().unwrap()[0].clone();
    let e = syslog_entry(first.split_inclusive('\n').next().unwrap(), "api.test");
    assert_eq!(e["route_id"], "r1");
    assert_eq!(e["request"]["uri"], "/get?x=1");
    assert_eq!(e["response"]["status"], 200);
}

/// The records in the Parquet files under `dir`, oldest first, each once.
fn log_store_records(dir: &Path) -> Vec<fuseone_gw::logstore::Record> {
    fn walk(dir: &Path, out: &mut Vec<PathBuf>) {
        for e in std::fs::read_dir(dir).into_iter().flatten().flatten() {
            let p = e.path();
            if p.is_dir() {
                walk(&p, out);
            } else if p.extension().is_some_and(|x| x == "parquet") {
                out.push(p);
            }
        }
    }
    let mut files = vec![];
    walk(dir, &mut files);
    let mut all: Vec<_> = files
        .iter()
        .flat_map(|f| {
            fuseone_gw::logstore::parquet::decode(std::fs::read(f).unwrap().into()).unwrap()
        })
        .collect();
    all.sort_by_key(|r| (r.time_ns, r.id));
    // A batch sent again (its answer lost) is read once, as queries do.
    all.dedup_by_key(|r| r.id);
    // Exclude the startup probe, but keep real unmatched requests.
    all.retain(|r| r.uri.as_deref() != Some("/__ready"));
    all
}

/// A `fuseone-gw logs serve` taking records into `dir/wal` and keeping
/// them in `dir/bucket`.
struct LogStore {
    child: std::process::Child,
    url: String,
    bucket: PathBuf,
}

impl Drop for LogStore {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

const INGEST_TOKEN: &str = "in-t0ken";

fn start_log_store(dir: &Path, port: u16, extra: &[&str]) -> LogStore {
    let mport = free_port();
    let bucket = dir.join("bucket");
    let child = Command::new(env!("CARGO_BIN_EXE_fuseone-gw"))
        .args([
            "logs",
            "serve",
            "--store",
            bucket.to_str().unwrap(),
            "--wal-dir",
            dir.join("wal").to_str().unwrap(),
            "--ingest-token",
            INGEST_TOKEN,
            "--listen",
            &format!("127.0.0.1:{port}"),
            "--metrics-listen",
            &format!("127.0.0.1:{mport}"),
            "--no-compact",
        ])
        .args(extra)
        .stdout(Stdio::null())
        .stderr(Stdio::inherit())
        .spawn()
        .unwrap();
    let url = format!("http://127.0.0.1:{port}");
    let c = client();
    eventually("logs serve starts", || {
        c.get(format!("{url}/healthz")).send().is_ok()
    });
    LogStore { child, url, bucket }
}

/// The data plane's flags sending its records to `url`.
fn sending_to(url: &str, extra: &[&str]) -> Vec<String> {
    [
        "--log-store",
        url,
        "--log-store-token",
        INGEST_TOKEN,
        "--log-store-batch-ms",
        "100",
    ]
    .iter()
    .chain(extra)
    .map(|s| s.to_string())
    .collect()
}

fn strs(v: &[String]) -> Vec<&str> {
    v.iter().map(String::as_str).collect()
}

#[test]
fn privacy_log_store_uses_the_filtered_uri_with_and_without_log_plugins() {
    let dir = tempfile::tempdir().unwrap();
    let store = start_log_store(dir.path(), free_port(), &["--flush-secs", "1"]);
    let flags = sending_to(&store.url, &["--log-store-environment", "prod"]);
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let (port, seen) = start_recorder();
    let auth = json!({"hide_credentials": true});
    let gw = start_gateway_with(
        json!({"routes": [
        {"id":"plain", "uri":"/plain", "upstream":up, "plugins":{"key-auth":auth}},
        {"id":"logged", "uri":"/logged", "upstream":up, "plugins":{
            "key-auth":auth, "http-logger":{"uri":format!("http://127.0.0.1:{port}/log"),"batch_max_size":1}}}
    ], "consumers":[{"username":"test", "plugins":{"key-auth":{"key":"fixture-query"}}}]}),
        &strs(&flags),
    );
    for path in ["plain", "logged"] {
        let response = client()
            .get(format!(
                "{}/{path}?q=blue&apikey=fixture-query&n=2",
                gw.base
            ))
            .send()
            .unwrap();
        assert_eq!(response.status(), 200);
        assert!(!response.text().unwrap().contains("fixture-query"));
    }
    assert_eq!(
        recorded_json(&seen, 1)[0]["request"]["uri"],
        "/logged?q=blue&n=2"
    );
    eventually("two log store records", || {
        log_store_records(&store.bucket).len() == 2
    });
    for record in log_store_records(&store.bucket) {
        let id = record.route_id.unwrap();
        assert_eq!(record.uri, Some(format!("/{id}?q=blue&n=2")));
    }
}

#[test]
fn privacy_refused_requests_omit_hidden_fields_without_changing_the_status() {
    let (port, seen) = start_recorder();
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let logger = json!({"uri":format!("http://127.0.0.1:{port}/log"), "batch_max_size":1,
        "log_format_extra":{"key":"$arg_apikey", "auth":"$http_authorization","line":"$request"}});
    let gw = start_gateway(json!({"routes":[
        {"id":"key","uri":"/key","upstream":up,"plugins":{"key-auth":{"hide_credentials":true},"http-logger":logger}},
        {"id":"basic","uri":"/basic","upstream":up,"plugins":{"basic-auth":{"hide_credentials":true},"http-logger":logger}}
    ]}));
    let c = client();
    assert_eq!(
        c.get(format!("{}/key?color=blue&apikey=fixture-query", gw.base))
            .send()
            .unwrap()
            .status(),
        401
    );
    assert_eq!(
        c.get(format!("{}/basic", gw.base))
            .header("authorization", "Basic fixture-header")
            .send()
            .unwrap()
            .status(),
        401
    );
    let entries = recorded_json(&seen, 2);
    for e in entries {
        assert_eq!(e["response"]["status"], 401);
        assert!(!e.to_string().contains("fixture-"), "{}", e["route_id"]);
        if e["route_id"] == "key" {
            assert_eq!(e["request"]["uri"], "/key?color=blue");
        }
    }
}

#[test]
fn privacy_upstream_error_summary_uses_the_filtered_uri() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("stderr");
    let gw = gateway_with_stderr(
        json!({"routes":[{"id":"error","uri":"/error",
        "upstream":{"nodes":{format!("127.0.0.1:{}",free_port()):1},"retries":0},
        "plugins":{"key-auth":{"hide_credentials":true}}}],
        "consumers":[{"username":"test","plugins":{"key-auth":{"key":"fixture-query"}}}]}),
        &[],
        std::fs::File::create(&path).unwrap().into(),
    );
    let r = client()
        .get(format!("{}/error?color=blue&apikey=fixture-query", gw.base))
        .send()
        .unwrap();
    assert!(r.status().is_server_error());
    eventually("upstream error", || {
        std::fs::read_to_string(&path)
            .unwrap()
            .contains("Fail to proxy")
    });
    let stderr = std::fs::read_to_string(&path).unwrap();
    assert!(!stderr.contains("fixture-query"));
    assert!(stderr.contains("/error?color=blue"));
}

#[test]
fn the_log_store_keeps_requests_in_parquet_files() {
    let upstream = start_echo_upstream();
    let dir = tempfile::tempdir().unwrap();
    let store = start_log_store(dir.path(), free_port(), &["--flush-secs", "1"]);
    let flags = sending_to(&store.url, &["--log-store-environment", "prod"]);
    let gw = start_gateway_with(base_config(upstream), &strs(&flags));
    let c = client();
    let r = c
        .get(format!("{}/get?x=1", gw.base))
        .header("host", "api.test")
        .header("user-agent", "probe/1")
        .header(
            "traceparent",
            "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
        )
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let r = c
        .get(format!("{}/secure/x", gw.base))
        .header("apikey", "alice-key")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    assert_eq!(
        c.get(format!("{}/secure/x", gw.base))
            .send()
            .unwrap()
            .status(),
        401
    );
    eventually("the requests uploaded", || {
        log_store_records(&store.bucket).len() == 3
    });
    let recs = log_store_records(&store.bucket);
    let get = &recs[0];
    assert_eq!(get.kind, "http");
    assert_eq!(get.route_id.as_deref(), Some("open"));
    assert_eq!(get.method.as_deref(), Some("GET"));
    assert_eq!(get.host.as_deref(), Some("api.test"));
    assert_eq!(get.uri.as_deref(), Some("/get?x=1"));
    assert_eq!(get.status, 200);
    assert_eq!(get.upstream_status, Some(200));
    assert_eq!(get.upstream_addr, Some(format!("127.0.0.1:{upstream}")));
    assert_eq!(get.client_ip, "127.0.0.1");
    assert_eq!(get.user_agent.as_deref(), Some("probe/1"));
    assert_eq!(
        get.trace_id.as_deref(),
        Some("4bf92f3577b34da6a3ce929d0e0e4736")
    );
    assert!(get.response_bytes > 0 && get.request_bytes > 0);
    assert_eq!(recs[1].consumer.as_deref(), Some("alice"));
    assert_eq!(recs[2].status, 401);
    assert_eq!(recs[2].consumer, None);
    // Filed by environment and hour.
    let path = walkdir_first(&store.bucket);
    assert!(path.starts_with(store.bucket.join("logs/prod")), "{path:?}");
    let metrics = c.get(&gw.metrics).send().unwrap().text().unwrap();
    assert!(
        metrics.contains("fuseone_gw_logstore_records_total{result=\"accepted\"}"),
        "{metrics}"
    );
    assert!(
        metrics.contains("fuseone_gw_logstore_batches_total{result=\"ok\"}"),
        "{metrics}"
    );
}

#[test]
fn callout_events_reach_the_log_store_and_the_metrics() {
    let upstream = start_echo_upstream();
    let up = json!({"nodes": {format!("127.0.0.1:{upstream}"): 1}});
    // the echo answers with the path it was called on: ids holding "deny"
    // are refused
    let co = json!({"uri": format!("http://localhost:{upstream}/risk/$arg_id?key=s3cret"),
        "exit_on_error": true, "error_status": 403, "error_message": "denied",
        "error_condition": [["$.path", "~~", "deny"]],
        "variables": [{"name": "looked", "source": "$.path"}]});
    let dir = tempfile::tempdir().unwrap();
    let store = start_log_store(dir.path(), free_port(), &["--flush-secs", "1"]);
    let flags = sending_to(&store.url, &[]);
    let gw = start_gateway_with(
        json!({"routes": [{"id": "pay", "uri": "/pay", "upstream": up, "plugins": {
            "http-callout": co,
            "response-rewrite": {"headers": {"set": {"X-Looked": "$ctx_looked"}}}}}]}),
        &strs(&flags),
    );
    let c = client();
    let r = c.get(format!("{}/pay?id=ok-1", gw.base)).send().unwrap();
    assert_eq!(r.status(), 200);
    assert_eq!(r.headers()["x-looked"], "/risk/ok-1?key=s3cret");
    let r = c.get(format!("{}/pay?id=deny-2", gw.base)).send().unwrap();
    assert_eq!(r.status(), 403);
    eventually("the requests uploaded", || {
        log_store_records(&store.bucket).len() == 2
    });
    let recs = log_store_records(&store.bucket);
    let events = |i: usize| -> Value {
        serde_json::from_str(recs[i].callouts.as_deref().expect("callout events")).unwrap()
    };
    let ok = &events(0)[0];
    assert_eq!(ok["event"], "ok");
    assert_eq!(ok["status"], 200);
    // the configured URL, its query left out
    assert_eq!(
        ok["url"],
        format!("http://localhost:{upstream}/risk/$arg_id?<omitted>")
    );
    let denied = &events(1)[0];
    assert_eq!(denied["event"], "rejected");
    assert_eq!(denied["rejected_with"], 403);
    assert!(
        denied["body"].as_str().unwrap().contains("/risk/deny-2"),
        "{denied}"
    );
    let metrics = c.get(&gw.metrics).send().unwrap().text().unwrap();
    for outcome in ["ok", "rejected"] {
        assert!(
            metrics.contains(&format!(
                "fuseone_gw_callout_total{{outcome=\"{outcome}\",route=\"pay\"}} 1"
            )),
            "{metrics}"
        );
    }
}

fn walkdir_first(dir: &Path) -> PathBuf {
    let mut p = dir.to_path_buf();
    while p.is_dir() {
        p = std::fs::read_dir(&p)
            .unwrap()
            .next()
            .unwrap()
            .unwrap()
            .path();
    }
    p
}

#[test]
fn a_data_plane_takes_a_log_store_address_not_a_bucket() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("config.json");
    write_config(&path, &json!({}));
    let out = Command::new(env!("CARGO_BIN_EXE_fuseone-gw"))
        .args([
            "--config",
            path.to_str().unwrap(),
            "--log-store",
            "s3://bucket/x",
        ])
        .output()
        .unwrap();
    assert!(!out.status.success());
    let err = String::from_utf8_lossy(&out.stderr);
    assert!(err.contains("http(s)://host:port"), "{err}");
}

#[test]
fn the_data_plane_sends_what_is_waiting_on_shutdown() {
    let upstream = start_echo_upstream();
    let dir = tempfile::tempdir().unwrap();
    let store = start_log_store(dir.path(), free_port(), &["--flush-secs", "1"]);
    let mut flags = sending_to(&store.url, &[]);
    *flags.last_mut().unwrap() = "3600000".into(); // --log-store-batch-ms
    flags.extend(["--shutdown-grace-secs".into(), "1".into()]);
    let gw = start_gateway_with(base_config(upstream), &strs(&flags));
    let c = client();
    assert_eq!(
        c.get(format!("{}/get", gw.base)).send().unwrap().status(),
        200
    );
    thread::sleep(Duration::from_millis(1500));
    assert!(log_store_records(&store.bucket).is_empty());
    // Pingora's graceful shutdown waits out its grace period before the
    // process exits; the batch goes then.
    unsafe { libc::kill(gw.child.id() as i32, libc::SIGTERM) };
    eventually("the waiting record sent and uploaded", || {
        log_store_records(&store.bucket).len() == 1
    });
    drop(gw);
}

// A request still under way at SIGTERM is logged too: the queue is emptied
// once no request is left, not when the signal comes.
#[test]
fn a_request_under_way_at_shutdown_is_logged() {
    let upstream = start_slow_upstream(Duration::from_millis(1500));
    let dir = tempfile::tempdir().unwrap();
    let store = start_log_store(dir.path(), free_port(), &["--flush-secs", "1"]);
    let flags = sending_to(&store.url, &["--shutdown-grace-secs", "3"]);
    let mut gw = start_gateway_with(base_config(upstream), &strs(&flags));
    let base = gw.base.clone();
    let inflight = thread::spawn(move || {
        client()
            .get(format!("{base}/get?under=way"))
            .send()
            .map(|r| r.status().as_u16())
    });
    thread::sleep(Duration::from_millis(300));
    unsafe { libc::kill(gw.child.id() as i32, libc::SIGTERM) };
    assert_eq!(inflight.join().unwrap().unwrap(), 200);
    let started = Instant::now();
    while !matches!(gw.child.try_wait(), Ok(Some(_))) {
        assert!(started.elapsed() < Duration::from_secs(20), "still running");
        thread::sleep(Duration::from_millis(100));
    }
    eventually("the request under way uploaded", || {
        log_store_records(&store.bucket)
            .iter()
            .any(|r| r.uri.as_deref() == Some("/get?under=way"))
    });
}

#[test]
fn the_log_store_uploads_after_a_crash_what_its_log_kept() {
    let upstream = start_echo_upstream();
    let dir = tempfile::tempdir().unwrap();
    let port = free_port();
    let mut store = start_log_store(dir.path(), port, &["--flush-secs", "3600"]);
    let flags = sending_to(&store.url, &[]);
    let gw = start_gateway_with(base_config(upstream), &strs(&flags));
    let c = client();
    for _ in 0..2 {
        assert_eq!(
            c.get(format!("{}/get", gw.base)).send().unwrap().status(),
            200
        );
    }
    // Kept: the log store answered the batch, nothing waits in the data plane.
    thread::sleep(Duration::from_millis(500));
    eventually("the batch kept", || {
        let m = c.get(&gw.metrics).send().unwrap().text().unwrap();
        m.contains("fuseone_gw_logstore_pending_records 0")
            && m.contains("fuseone_gw_logstore_batches_total{result=\"ok\"}")
    });
    store.child.kill().unwrap(); // SIGKILL: no shutdown flush
    store.child.wait().unwrap();
    assert!(log_store_records(&store.bucket).is_empty());
    drop(store);

    let store = start_log_store(dir.path(), port, &["--flush-secs", "1"]);
    eventually("the kept records uploaded", || {
        log_store_records(&store.bucket).len() == 2
    });
}

#[test]
fn the_data_plane_holds_its_records_while_the_log_store_is_down() {
    let upstream = start_echo_upstream();
    let dir = tempfile::tempdir().unwrap();
    let port = free_port();
    let url = format!("http://127.0.0.1:{port}");
    let flags = sending_to(&url, &[]);
    let gw = start_gateway_with(base_config(upstream), &strs(&flags));
    let c = client();
    for i in 0..3 {
        let r = c.get(format!("{}/get?n={i}", gw.base)).send().unwrap();
        assert_eq!(r.status(), 200);
    }
    eventually("a send failed", || {
        let m = c.get(&gw.metrics).send().unwrap().text().unwrap();
        m.contains("fuseone_gw_logstore_batches_total{result=\"error\"}")
    });
    let store = start_log_store(dir.path(), port, &["--flush-secs", "1"]);
    eventually("the held records sent once it is up", || {
        log_store_records(&store.bucket).len() == 3
    });
    let uris: Vec<_> = log_store_records(&store.bucket)
        .into_iter()
        .map(|r| r.uri.unwrap())
        .collect();
    assert_eq!(uris, ["/get?n=0", "/get?n=1", "/get?n=2"]);
}

#[test]
fn the_log_store_keeps_stream_connections() {
    let a = start_tcp_echo("a");
    let (p1, p2) = (free_port(), free_port());
    let dir = tempfile::tempdir().unwrap();
    let store = start_log_store(dir.path(), free_port(), &["--flush-secs", "1"]);
    let up = json!({"nodes": {format!("127.0.0.1:{a}"): 1}});
    let mut flags: Vec<String> = [
        "--stream-ports",
        &format!("{p1},{p2}"),
        "--stream-bind",
        "127.0.0.1",
    ]
    .iter()
    .map(|s| s.to_string())
    .collect();
    flags.extend(sending_to(&store.url, &[]));
    let _gw = start_gateway_with(
        json!({"stream_routes": [
            {"id": "s1", "server_port": p1, "upstream": up},
            {"id": "deny", "server_port": p2, "upstream": up,
             "plugins": {"ip-restriction": {"blacklist": ["127.0.0.0/8"]}}}
        ]}),
        &strs(&flags),
    );
    eventually("port of s1 opens", || {
        stream_call(p1, "hi").as_deref() == Ok("a:hi")
    });
    assert_eq!(stream_call(p2, "x"), Err("closed".into()));
    eventually("the connections uploaded", || {
        log_store_records(&store.bucket).len() == 2
    });
    let recs = log_store_records(&store.bucket);
    let ok = recs
        .iter()
        .find(|r| r.route_id.as_deref() == Some("s1"))
        .unwrap();
    assert_eq!((ok.kind.as_str(), ok.status), ("stream", 200));
    assert_eq!(ok.protocol, "TCP");
    assert_eq!(ok.upstream_addr, Some(format!("127.0.0.1:{a}")));
    assert_eq!((ok.request_bytes, ok.response_bytes), (3, 5));
    let refused = recs
        .iter()
        .find(|r| r.route_id.as_deref() == Some("deny"))
        .unwrap();
    assert_eq!(refused.status, 1);
}

#[test]
fn logs_serve_answers_queries_from_the_bucket() {
    let upstream = start_echo_upstream();
    let dir = tempfile::tempdir().unwrap();
    let store = start_log_store(
        dir.path(),
        free_port(),
        &[
            "--flush-secs",
            "1",
            "--token",
            "t0ken",
            "--environment",
            "prod",
        ],
    );
    let flags = sending_to(&store.url, &["--log-store-environment", "prod"]);
    let gw = start_gateway_with(base_config(upstream), &strs(&flags));
    let c = client();
    for i in 0..3 {
        let r = c.get(format!("{}/get?n={i}", gw.base)).send().unwrap();
        assert_eq!(r.status(), 200);
    }
    let r = c
        .get(format!("{}/secure/x", gw.base))
        .header("apikey", "alice-key")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    eventually("the requests uploaded", || {
        log_store_records(&store.bucket).len() == 4
    });

    let api = &store.url;
    let get = |q: &str| {
        c.get(format!("{api}/v1/logs?{q}"))
            .bearer_auth("t0ken")
            .send()
            .unwrap()
    };
    assert_eq!(
        c.get(format!("{api}/v1/logs")).send().unwrap().status(),
        401
    );
    // The data planes' token reads nothing.
    assert_eq!(
        c.get(format!("{api}/v1/logs"))
            .bearer_auth(INGEST_TOKEN)
            .send()
            .unwrap()
            .status(),
        401
    );
    let r = get("limit=10");
    assert_eq!(r.status(), 200);
    let body: Value = r.json().unwrap();
    let recs = body["records"].as_array().unwrap();
    let ours: Vec<&Value> = recs.iter().filter(|r| r["route_id"].is_string()).collect();
    assert_eq!(ours.len(), 4, "{body}");
    assert_eq!(ours[0]["consumer"], "alice", "newest first");
    assert_eq!(ours[3]["uri"], "/get?n=0");
    let body: Value = get("consumer=alice").json().unwrap();
    assert_eq!(body["records"].as_array().unwrap().len(), 1);
    let body: Value = get("route_id=open&q=n%3D2").json().unwrap();
    assert_eq!(body["records"][0]["uri"], "/get?n=2");
    assert_eq!(get("status=nope").status(), 400);
}

/// An upstream that takes the request and never answers.
fn start_silent_upstream() -> u16 {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    thread::spawn(move || {
        for stream in listener.incoming().flatten() {
            thread::spawn(move || {
                let mut s = stream;
                let mut buf = [0u8; 4096];
                while matches!(s.read(&mut buf), Ok(n) if n > 0) {}
            });
        }
    });
    port
}

// With no `timeout` on the upstream, a silent one is given up on like
// nginx does (60 s by default, --upstream-timeout-secs), not waited for.
#[test]
fn a_silent_upstream_is_given_up_on_by_default() {
    let silent = start_silent_upstream();
    let gw = start_gateway_with(base_config(silent), &["--upstream-timeout-secs", "1"]);
    let started = Instant::now();
    let res = client().get(format!("{}/get", gw.base)).send().unwrap();
    assert_eq!(res.status(), 504);
    let took = started.elapsed();
    assert!(
        took >= Duration::from_millis(900) && took < Duration::from_secs(4),
        "{took:?}"
    );

    // the upstream's own timeout wins
    let mut config = base_config(silent);
    config["routes"][0]["upstream"]["timeout"] = json!({"connect": 1, "send": 1, "read": 2});
    let gw = start_gateway_with(config, &["--upstream-timeout-secs", "1"]);
    let started = Instant::now();
    let res = client().get(format!("{}/get", gw.base)).send().unwrap();
    assert_eq!(res.status(), 504);
    assert!(
        started.elapsed() >= Duration::from_millis(1900),
        "{:?}",
        started.elapsed()
    );
}

/// An upstream that answers 200 after `delay`.
fn start_slow_upstream(delay: Duration) -> u16 {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    thread::spawn(move || {
        for stream in listener.incoming().flatten() {
            thread::spawn(move || {
                let mut reader = BufReader::new(stream.try_clone().unwrap());
                let mut line = String::new();
                while reader.read_line(&mut line).unwrap_or(0) > 2 {
                    line.clear();
                }
                thread::sleep(delay);
                let mut out = stream;
                let _ = out.write_all(
                    b"HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\nslow",
                );
            });
        }
    });
    port
}

// SIGTERM: requests under way finish, and the process exits once the grace
// period (--shutdown-grace-secs, Pingora's 300 s by default) is over.
#[test]
fn the_shutdown_grace_period_is_a_flag() {
    let up = start_slow_upstream(Duration::from_millis(1500));
    let gw = start_gateway_with(base_config(up), &["--shutdown-grace-secs", "2"]);
    let base = gw.base.clone();
    let inflight = thread::spawn(move || {
        client()
            .get(format!("{base}/get"))
            .send()
            .map(|r| r.status().as_u16())
    });
    thread::sleep(Duration::from_millis(300));
    let started = Instant::now();
    unsafe { libc::kill(gw.child.id() as i32, libc::SIGTERM) };
    assert_eq!(inflight.join().unwrap().unwrap(), 200);
    let mut gw = gw;
    let exited = loop {
        if let Ok(Some(_)) = gw.child.try_wait() {
            break started.elapsed();
        }
        assert!(started.elapsed() < Duration::from_secs(20), "still running");
        thread::sleep(Duration::from_millis(100));
    };
    assert!(
        exited >= Duration::from_millis(1900) && exited < Duration::from_secs(12),
        "{exited:?}"
    );
}

const WAF_RULES: &str = r#"
SecRequestBodyAccess On
SecRule ARGS:q "@contains attack" "id:1001,phase:1,deny,status:403,log,msg:'attack in q'"
SecRule ARGS:note "@contains evil" "id:1003,phase:2,deny,status:403,log"
"#;

/// A gateway that can run the rules above, with `config`.
fn start_waf_gateway(config: Value) -> (Gateway, tempfile::TempDir) {
    let dir = tempfile::tempdir().unwrap();
    let rules = dir.path().join("rules.conf");
    std::fs::write(&rules, WAF_RULES).unwrap();
    let gw = start_gateway_with(config, &["--waf-rules", rules.to_str().unwrap()]);
    (gw, dir)
}

/// `base_config` with a block profile naming the routes `open` and
/// `secure`, a detect one naming none, and `free`, with no WAF.
fn waf_config(upstream: u16) -> Value {
    let mut config = base_config(upstream);
    config["waf_profiles"] = json!([
        {"id": "strict", "mode": "block", "routes": ["open", "secure"]},
        {"id": "watch", "mode": "detect"}
    ]);
    let routes = config["routes"].as_array_mut().unwrap();
    routes.push(json!({"id": "free", "uri": "/free", "upstream_id": "u1"}));
    config
}

fn status(c: &reqwest::blocking::Client, url: String) -> u16 {
    c.get(url).send().unwrap().status().as_u16()
}

#[test]
fn the_waf_runs_on_the_routes_its_profiles_name_before_any_plugin() {
    let (gw, _rules) = start_waf_gateway(waf_config(start_echo_upstream()));
    let c = client();
    assert_eq!(status(&c, format!("{}/get?q=hello", gw.base)), 200);
    assert_eq!(status(&c, format!("{}/get?q=an+attack", gw.base)), 403);
    // before key-auth, which would answer 401
    assert_eq!(status(&c, format!("{}/secure/x?q=attack", gw.base)), 403);
    // a route no profile names is not inspected
    assert_eq!(status(&c, format!("{}/free?q=an+attack", gw.base)), 200);
    // the body
    let res = c
        .post(format!("{}/get", gw.base))
        .header("content-type", "application/x-www-form-urlencoded")
        .body("note=pure+evil")
        .send()
        .unwrap();
    assert_eq!(res.status(), 403);
    let res = c
        .post(format!("{}/get", gw.base))
        .header("content-type", "application/x-www-form-urlencoded")
        .body("note=kind+words")
        .send()
        .unwrap();
    assert_eq!(res.status(), 200);
    let echo: Value = res.json().unwrap();
    assert_eq!(echo["body"], "note=kind+words", "the body read is sent on");
    wait_for_metric(
        &gw,
        r#"fuseone_gw_waf_requests_total{profile="strict",verdict="blocked"} 3"#,
    );
    wait_for_metric(
        &gw,
        r#"fuseone_gw_waf_requests_total{profile="strict",verdict="pass"} 2"#,
    );
}

#[test]
fn a_service_binds_its_routes_and_a_route_a_profile_names_wins() {
    let mut config = waf_config(start_echo_upstream());
    config["services"] = json!([{"id": "s1", "upstream_id": "u1"}]);
    config["waf_profiles"] = json!([
        {"id": "strict", "mode": "block", "services": ["s1"]},
        {"id": "watch", "mode": "detect", "routes": ["b"]}
    ]);
    config["routes"] = json!([
        {"id": "a", "uri": "/a", "service_id": "s1"},
        {"id": "b", "uri": "/b", "service_id": "s1"}
    ]);
    let (gw, _rules) = start_waf_gateway(config);
    let c = client();
    assert_eq!(status(&c, format!("{}/a?q=attack", gw.base)), 403);
    assert_eq!(status(&c, format!("{}/b?q=attack", gw.base)), 200);
    wait_for_metric(
        &gw,
        r#"fuseone_gw_waf_requests_total{profile="watch",verdict="detected"} 1"#,
    );
}

#[test]
fn a_platform_flow_binds_a_host_over_the_routes_profiles() {
    let mut config = waf_config(start_echo_upstream());
    config["waf_profiles"] = json!([
        {"id": "strict", "mode": "block"},
        {"id": "watch", "mode": "detect", "routes": ["free"]}
    ]);
    config["platform_flows"] = json!([
        {"id": "edge", "hosts": ["api.example.com"],
         "plugins": {"waf": {"profile": "strict"}}}
    ]);
    config["routes"] = json!([
        {"id": "free", "uri": "/free", "upstream_id": "u1"},
        {"id": "other", "uri": "/other", "upstream_id": "u1"}
    ]);
    let (gw, _rules) = start_waf_gateway(config);
    let c = client();
    let on_host = |path: &str| {
        c.get(format!("{}{path}?q=attack", gw.base))
            .header("host", "api.example.com")
            .send()
            .unwrap()
            .status()
    };
    assert_eq!(on_host("/free"), 403, "the flow's profile wins");
    assert_eq!(on_host("/other"), 403);
    // other hosts: the route's own profile, or none
    assert_eq!(status(&c, format!("{}/free?q=attack", gw.base)), 200);
    assert_eq!(status(&c, format!("{}/other?q=attack", gw.base)), 200);
    wait_for_metric(
        &gw,
        r#"fuseone_gw_waf_requests_total{profile="watch",verdict="detected"} 1"#,
    );
}

#[test]
fn a_profile_change_is_picked_up_on_reload_and_a_conflict_fails_closed() {
    let mut config = waf_config(start_echo_upstream());
    config["waf_profiles"][0]["mode"] = json!("detect");
    config["waf_profiles"][1]["routes"] = json!(["secure"]);
    let (gw, _rules) = start_waf_gateway(config.clone());
    let c = client();
    assert_eq!(status(&c, format!("{}/get?q=attack", gw.base)), 200);
    // a route two profiles name is not served
    assert_eq!(status(&c, format!("{}/secure/x", gw.base)), 503);

    config["waf_profiles"][0]["mode"] = json!("block");
    write_config(&gw.config, &config);
    eventually("the block mode", || {
        status(&c, format!("{}/get?q=attack", gw.base)) == 403
    });
}

#[test]
fn the_log_store_keeps_the_wafs_verdicts() {
    let dir = tempfile::tempdir().unwrap();
    let store = start_log_store(dir.path(), free_port(), &["--flush-secs", "1"]);
    let rules = dir.path().join("rules.conf");
    std::fs::write(&rules, WAF_RULES).unwrap();
    let mut config = waf_config(start_echo_upstream());
    config["waf_profiles"][1]["routes"] = json!(["free"]);
    let mut flags = sending_to(&store.url, &["--log-store-environment", "prod"]);
    flags.extend([
        "--waf-rules".to_string(),
        rules.to_str().unwrap().to_string(),
    ]);
    let gw = start_gateway_with(config, &strs(&flags));
    let c = client();
    assert_eq!(status(&c, format!("{}/get?q=an+attack", gw.base)), 403);
    assert_eq!(status(&c, format!("{}/free?q=attack", gw.base)), 200);
    assert_eq!(status(&c, format!("{}/get?q=fine", gw.base)), 200);
    assert_eq!(
        status(&c, format!("{}/unsupported?q=attack", gw.base)),
        503,
        "a route no profile names"
    );
    eventually("the requests uploaded", || {
        log_store_records(&store.bucket).len() == 4
    });
    let recs = log_store_records(&store.bucket);
    let waf = |i: usize| {
        let r = &recs[i];
        (
            r.waf_profile.as_deref(),
            r.waf_verdict.as_deref(),
            r.waf_rules.as_deref(),
        )
    };
    assert_eq!(
        waf(0),
        (
            Some("strict"),
            Some("blocked"),
            Some(r#"[{"id":1001,"msg":"attack in q"}]"#)
        )
    );
    assert_eq!(
        waf(1),
        (
            Some("watch"),
            Some("detected"),
            Some(r#"[{"id":1001,"msg":"attack in q"}]"#)
        )
    );
    assert_eq!(waf(2), (Some("strict"), Some("pass"), None));
    assert_eq!(waf(3), (None, None, None));
}

/// The verdict is counted once the request is logged, after the answer.
fn wait_for_metric(gw: &Gateway, line: &str) {
    let deadline = Instant::now() + Duration::from_secs(5);
    loop {
        let metrics = client().get(&gw.metrics).send().unwrap().text().unwrap();
        if metrics.contains(line) {
            return;
        }
        assert!(Instant::now() < deadline, "no {line} in {metrics}");
        thread::sleep(Duration::from_millis(50));
    }
}

// Active checks start with the configuration, not with the first request:
// the node is probed before any client comes.
#[test]
fn active_checks_run_before_the_first_request() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    let probes = std::sync::Arc::new(AtomicUsize::new(0));
    let seen = probes.clone();
    thread::spawn(move || {
        for mut stream in listener.incoming().flatten() {
            let mut buf = [0u8; 1024];
            let n = stream.read(&mut buf).unwrap_or(0);
            if buf[..n].starts_with(b"GET /probe ") {
                seen.fetch_add(1, Ordering::SeqCst);
            }
            let _ = stream
                .write_all(b"HTTP/1.1 200 OK\r\ncontent-length: 2\r\nconnection: close\r\n\r\nok");
        }
    });
    let config = json!({"routes": [{"id": "r", "uri": "/orders", "upstream": {
        "nodes": {format!("127.0.0.1:{port}"): 1},
        "checks": {"active": {"http_path": "/probe",
                              "healthy": {"interval": 1}, "unhealthy": {"interval": 1}}}}}]});
    let _gw = start_gateway(config);
    eventually("a probe without traffic", || {
        probes.load(Ordering::SeqCst) > 0
    });
}

#[test]
fn client_cert_behind_an_ingress_checks_the_ingress_not_the_client_it_names() {
    let root = testcert::ca("Test CA");
    let (pem, _) = testcert::client("alice", &root, 30, 5);
    let header = url::form_urlencoded::byte_serialize(pem.as_bytes())
        .collect::<String>()
        .replace('+', "%20");
    let mut cfg = base_config(start_echo_upstream());
    cfg["routes"][0]["plugins"] = json!({
        "client-cert": {"source":"header", "ca": root.0, "trusted_addresses":["127.0.0.1"]},
        "response-rewrite": {"headers":{"set":{
            "X-Client":"$remote_addr", "X-Peer":"$realip_remote_addr", "X-CN":"$ctx_client_cert_cn"
        }}}
    });
    let gw = start_gateway_with(
        cfg,
        &[
            "--trusted-addresses",
            "127.0.0.1",
            "--real-ip-header",
            "X-Forwarded-For",
        ],
    );
    let c = client();
    let req = || {
        c.get(format!("{}/get", gw.base))
            .header("ssl-client-cert", &header)
    };
    let direct = req().send().unwrap();
    assert_eq!(
        direct.status(),
        200,
        "certificate without the listener resolving the client"
    );
    let forwarded = req()
        .header("x-forwarded-for", "203.0.113.9")
        .send()
        .unwrap();
    assert_eq!(
        forwarded.status(),
        200,
        "same certificate with the listener resolving the client"
    );
    assert_eq!(forwarded.headers()["x-client"], "203.0.113.9");
    assert_eq!(forwarded.headers()["x-peer"], "127.0.0.1");
    assert_eq!(forwarded.headers()["x-cn"], "alice");
}

/// With --real-ip-header, the client a trusted proxy names is the client of
/// everything: route matching, the WAF, the upstream's X-Real-IP; the hop
/// is what X-Forwarded-For gets.
#[test]
fn the_listener_takes_the_client_from_trusted_proxies_before_the_route() {
    let up = start_echo_upstream();
    let mut config = base_config(up);
    config["routes"].as_array_mut().unwrap().push(json!({
        "id": "partners", "uri": "/partners", "upstream_id": "u1",
        "remote_addrs": ["203.0.113.0/24"]
    }));
    config["waf_profiles"] = json!([{"id": "strict", "mode": "block", "routes": ["open"]}]);
    let dir = tempfile::tempdir().unwrap();
    let rules = dir.path().join("rules.conf");
    std::fs::write(
        &rules,
        r#"SecRule REMOTE_ADDR "@ipMatch 203.0.113.66" "id:2001,phase:1,deny,status:403""#,
    )
    .unwrap();
    let gw = start_gateway_with(
        config,
        &[
            "--trusted-addresses",
            "127.0.0.1",
            "--real-ip-header",
            "X-Forwarded-For",
            "--waf-rules",
            rules.to_str().unwrap(),
        ],
    );
    let c = client();
    let get = |path: &str, xff: Option<&str>| {
        let mut r = c.get(format!("{}{path}", gw.base));
        if let Some(v) = xff {
            r = r.header("x-forwarded-for", v);
        }
        r.send().unwrap()
    };
    // the route's remote_addrs see the client
    let r = get("/partners", Some("203.0.113.9"));
    assert_eq!(r.status(), 200);
    let echo: Value = r.json().unwrap();
    assert_eq!(echo["headers"]["x-real-ip"], "203.0.113.9");
    assert_eq!(echo["headers"]["x-forwarded-for"], "203.0.113.9, 127.0.0.1");
    assert_eq!(get("/partners", None).status(), 404);
    // read right to left: a client cannot pass for another on the left
    assert_eq!(
        get("/partners", Some("203.0.113.9, 198.51.100.7")).status(),
        404
    );
    // the WAF sees the client too
    assert_eq!(get("/get", Some("203.0.113.66")).status(), 403);
    assert_eq!(get("/get", Some("203.0.113.67")).status(), 200);
}

#[test]
fn the_upstream_gets_every_x_forwarded_for_line_and_the_hop() {
    let cfg = base_config(start_echo_upstream());
    let gw = start_gateway_with(
        cfg,
        &[
            "--trusted-addresses",
            "127.0.0.1,10.1.2.3",
            "--real-ip-header",
            "X-Forwarded-For",
        ],
    );
    let response = client()
        .get(format!("{}/get", gw.base))
        .header("x-forwarded-for", "203.0.113.9")
        .header("x-forwarded-for", "10.1.2.3")
        .send()
        .unwrap();
    assert_eq!(response.status(), 200);
    let echo: Value = response.json().unwrap();
    assert_eq!(echo["headers"]["x-real-ip"], "203.0.113.9");
    assert_eq!(
        echo["headers"]["x-forwarded-for"],
        "203.0.113.9, 10.1.2.3, 127.0.0.1"
    );
}

#[test]
fn the_client_a_trusted_proxy_names_is_the_one_logged() {
    let dir = tempfile::tempdir().unwrap();
    let store = start_log_store(dir.path(), free_port(), &["--flush-secs", "1"]);
    let flags = sending_to(
        &store.url,
        &[
            "--trusted-addresses",
            "127.0.0.1",
            "--real-ip-header",
            "CF-Connecting-IP",
        ],
    );
    let gw = start_gateway_with(base_config(start_echo_upstream()), &strs(&flags));
    let r = client()
        .get(format!("{}/get", gw.base))
        .header("cf-connecting-ip", "203.0.113.9")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    eventually("request uploaded", || {
        !log_store_records(&store.bucket).is_empty()
    });
    assert_eq!(log_store_records(&store.bucket)[0].client_ip, "203.0.113.9");
}

#[test]
fn the_client_a_trusted_proxy_names_scopes_platform_flows() {
    let mut cfg = base_config(start_echo_upstream());
    cfg["platform_flows"] = json!([{
        "id":"stamp", "stage":"post", "vars":[["remote_addr","==","203.0.113.9"]],
        "plugins":{"response-rewrite":{"headers":{"set":{"X-Flow-Client":"$remote_addr"}}}}
    }]);
    let gw = start_gateway_with(
        cfg,
        &[
            "--trusted-addresses",
            "127.0.0.1",
            "--real-ip-header",
            "X-Forwarded-For",
        ],
    );
    let r = client()
        .get(format!("{}/get", gw.base))
        .header("x-forwarded-for", "203.0.113.9")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    assert_eq!(r.headers()["x-flow-client"], "203.0.113.9");
}

/// As APISIX 3.21 with `trusted_addresses`: a trusted proxy's own forwarding
/// headers reach the plugins and the upstream (redirect's http_to_https
/// behind a TLS-terminating ingress no longer loops); from any other peer
/// the gateway's replace them and its X-Forwarded-For is dropped; Forwarded
/// is dropped unless a trusted proxy sent it.
#[test]
fn a_trusted_proxys_forwarding_headers_are_kept() {
    let mut cfg = base_config(start_echo_upstream());
    cfg["routes"].as_array_mut().unwrap().push(json!({
        "id": "secure-only", "uri": "/only-https", "upstream_id": "u1",
        "plugins": {"redirect": {"http_to_https": true}}
    }));
    let c = reqwest::blocking::Client::builder()
        .redirect(reqwest::redirect::Policy::none())
        .timeout(Duration::from_secs(5))
        .build()
        .unwrap();
    let send = |gw: &Gateway, path: &str| {
        c.get(format!("{}{path}", gw.base))
            .header("host", "api.internal:9080")
            .header("x-forwarded-proto", "https")
            .header("x-forwarded-host", "api.example.com")
            .header("x-forwarded-port", "443")
            .header("forwarded", "for=203.0.113.9;proto=https")
            .header("x-forwarded-for", "203.0.113.9")
            .send()
            .unwrap()
    };
    let headers =
        |gw: &Gateway| -> Value { send(gw, "/get").json::<Value>().unwrap()["headers"].clone() };

    let trusted = start_gateway_with(cfg.clone(), &["--trusted-addresses", "127.0.0.1"]);
    assert_eq!(
        send(&trusted, "/only-https").status(),
        200,
        "no redirect loop"
    );
    let h = headers(&trusted);
    assert_eq!(h["x-forwarded-proto"], "https");
    assert_eq!(h["x-forwarded-host"], "api.example.com");
    assert_eq!(h["x-forwarded-port"], "443");
    assert_eq!(h["forwarded"], "for=203.0.113.9;proto=https");
    assert_eq!(h["x-forwarded-for"], "203.0.113.9, 127.0.0.1");

    // With listener real-IP enabled, the TLS terminator is still the peer.
    let listener = start_gateway_with(
        cfg.clone(),
        &[
            "--trusted-addresses",
            "127.0.0.1",
            "--real-ip-header",
            "X-Forwarded-For",
        ],
    );
    assert_eq!(
        send(&listener, "/only-https").status(),
        200,
        "TLS already terminated at the ingress"
    );
    let h = headers(&listener);
    assert_eq!(h["x-real-ip"], "203.0.113.9");
    assert_eq!(h["x-forwarded-proto"], "https");
    assert_eq!(h["x-forwarded-for"], "203.0.113.9, 127.0.0.1");

    let untrusted = start_gateway_with(cfg.clone(), &["--trusted-addresses", "10.0.0.1"]);
    assert_eq!(send(&untrusted, "/only-https").status(), 301);
    let h = headers(&untrusted);
    assert_eq!(h["x-forwarded-proto"], "http");
    assert_eq!(h["x-forwarded-host"], "api.internal:9080");
    assert_eq!(h["x-forwarded-port"], "9080");
    assert!(h.get("forwarded").is_none(), "{h}");
    assert_eq!(
        h["x-forwarded-for"], "127.0.0.1",
        "an untrusted chain is dropped"
    );

    // no trust boundary: the chain is kept, the rest replaced
    let none = start_gateway(cfg);
    let h = headers(&none);
    assert_eq!(h["x-forwarded-proto"], "http");
    assert!(h.get("forwarded").is_none(), "{h}");
    assert_eq!(h["x-forwarded-for"], "203.0.113.9, 127.0.0.1");
}

#[test]
fn the_waf_sees_the_forwarding_headers_the_client_sent() {
    let mut config = waf_config(start_echo_upstream());
    config["waf_profiles"][0]["mode"] = json!("detect");
    let dir = tempfile::tempdir().unwrap();
    let rules = dir.path().join("rules.conf");
    std::fs::write(
        &rules,
        r#"SecRule REQUEST_HEADERS:X-Forwarded-For "@streq 203.0.113.9" "id:2082,phase:1,pass,log,msg:'original XFF'""#,
    )
    .unwrap();
    let gw = start_gateway_with(
        config,
        &[
            "--waf-rules",
            rules.to_str().unwrap(),
            "--trusted-addresses",
            "10.0.0.1",
        ],
    );
    let r = client()
        .get(format!("{}/get", gw.base))
        .header("x-forwarded-for", "203.0.113.9")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let echo: Value = r.json().unwrap();
    assert_eq!(echo["headers"]["x-forwarded-for"], "127.0.0.1");
    wait_for_metric(
        &gw,
        r#"fuseone_gw_waf_requests_total{profile="strict",verdict="detected"} 1"#,
    );
}

#[test]
fn the_waf_sees_every_line_of_a_forwarding_header_the_gateway_replaces() {
    let mut config = waf_config(start_echo_upstream());
    config["waf_profiles"][0]["mode"] = json!("detect");
    let dir = tempfile::tempdir().unwrap();
    let rules = dir.path().join("rules.conf");
    std::fs::write(
        &rules,
        r#"SecRule REQUEST_HEADERS:X-Forwarded-For "@streq 198.51.100.4" "id:2083,phase:1,pass,log,msg:'second XFF line'""#,
    )
    .unwrap();
    let gw = start_gateway_with(
        config,
        &[
            "--waf-rules",
            rules.to_str().unwrap(),
            "--trusted-addresses",
            "10.0.0.1",
        ],
    );
    let r = client()
        .get(format!("{}/get", gw.base))
        .header("x-forwarded-for", "203.0.113.9")
        .header("x-forwarded-for", "198.51.100.4")
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    wait_for_metric(
        &gw,
        r#"fuseone_gw_waf_requests_total{profile="strict",verdict="detected"} 1"#,
    );
}

#[test]
fn forwarding_a_trusted_proxys_rfc7239_list_keeps_both_lines() {
    let gw = start_gateway_with(
        base_config(start_echo_upstream()),
        &["--trusted-addresses", "127.0.0.1"],
    );
    let echo: Value = client()
        .get(format!("{}/get", gw.base))
        .header("forwarded", "for=203.0.113.9;proto=https")
        .header("forwarded", "for=198.51.100.4")
        .send()
        .unwrap()
        .json()
        .unwrap();
    assert_eq!(
        echo["headers"]["forwarded"],
        "for=203.0.113.9;proto=https, for=198.51.100.4"
    );
}

// ---- WebSocket ----------------------------------------------------------

/// A WebSocket upstream: answers the upgrade with 101 and then echoes every
/// byte back. The request head it got is sent on `heads`.
fn start_websocket_upstream() -> (u16, std::sync::mpsc::Receiver<String>) {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    let (tx, heads) = std::sync::mpsc::channel();
    thread::spawn(move || {
        for stream in listener.incoming().flatten() {
            let tx = tx.clone();
            thread::spawn(move || {
                let mut reader = BufReader::new(stream.try_clone().unwrap());
                let mut out = stream;
                let mut head = String::new();
                loop {
                    let mut line = String::new();
                    if reader.read_line(&mut line).unwrap_or(0) == 0 {
                        return;
                    }
                    if line == "\r\n" {
                        break;
                    }
                    head.push_str(&line.to_ascii_lowercase());
                }
                let upgrade = head.contains("\r\nupgrade: websocket\r\n");
                let _ = tx.send(head);
                if !upgrade {
                    let _ = out
                        .write_all(b"HTTP/1.1 426 Upgrade Required\r\ncontent-length: 0\r\n\r\n");
                    return;
                }
                out.write_all(
                    b"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\
                      Connection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n",
                )
                .unwrap();
                // the server speaks first, then echoes
                out.write_all(b"hello").unwrap();
                let mut buf = [0u8; 1024];
                loop {
                    match reader.read(&mut buf) {
                        Ok(0) | Err(_) => return,
                        Ok(n) => {
                            if out.write_all(&buf[..n]).is_err() {
                                return;
                            }
                        }
                    }
                }
            });
        }
    });
    (port, heads)
}

/// Sends a WebSocket upgrade for `path` and returns the connection and the
/// status line and headers of the answer.
fn websocket_upgrade(gw: &Gateway, path: &str) -> (TcpStream, String) {
    let addr = gw.base.trim_start_matches("http://");
    let mut s = TcpStream::connect(addr).unwrap();
    s.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
    write!(
        s,
        "GET {path} HTTP/1.1\r\nHost: ws.test\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\
         Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"
    )
    .unwrap();
    // read the answer's head byte by byte: what follows is the tunnel's
    let mut head = Vec::new();
    let mut byte = [0u8; 1];
    while !head.ends_with(b"\r\n\r\n") {
        if s.read(&mut byte).unwrap_or(0) == 0 {
            break;
        }
        head.push(byte[0]);
    }
    (s, String::from_utf8_lossy(&head).to_ascii_lowercase())
}

fn websocket_config(upstream: u16) -> Value {
    let up = json!({"nodes": {format!("127.0.0.1:{upstream}"): 1}});
    json!({
        "routes": [
            {"id": "ws", "uri": "/ws", "enable_websocket": true, "upstream": up},
            {"id": "plain", "uri": "/plain", "upstream": up},
            {"id": "by-service", "uri": "/svc", "service_id": "s1"},
            {"id": "off", "uri": "/off", "service_id": "s1", "enable_websocket": false},
            {"id": "rewritten", "uri": "/rewritten", "upstream": up, "plugins": {
                "proxy-rewrite": {"headers": {"set": {"Upgrade": "websocket", "Connection": "Upgrade"}}}
            }}
        ],
        "services": [{"id": "s1", "enable_websocket": true, "upstream": up}]
    })
}

#[test]
fn websocket_routes_tunnel_both_ways_after_the_upgrade() {
    let (port, heads) = start_websocket_upstream();
    let gw = start_gateway(websocket_config(port));
    for path in ["/ws", "/svc"] {
        let (mut s, head) = websocket_upgrade(&gw, path);
        assert!(head.starts_with("http/1.1 101"), "{path}: {head}");
        assert!(head.contains("upgrade: websocket"), "{path}: {head}");
        let sent = heads.recv_timeout(Duration::from_secs(5)).unwrap();
        assert!(
            sent.contains("sec-websocket-key: dghlihnhbxbszsbub25jzq=="),
            "{sent}"
        );
        let mut buf = [0u8; 5];
        s.read_exact(&mut buf).unwrap();
        assert_eq!(&buf, b"hello", "{path}: the server's first frame");
        for msg in [
            &b"ping-1"[..],
            &[0x81, 0x02, b'h', b'i'][..],
            &[7u8; 700][..],
        ] {
            s.write_all(msg).unwrap();
            let mut back = vec![0u8; msg.len()];
            s.read_exact(&mut back).unwrap();
            assert_eq!(back, msg, "{path}");
        }
    }
}

#[test]
fn without_enable_websocket_the_upgrade_does_not_reach_the_upstream() {
    let (port, heads) = start_websocket_upstream();
    let gw = start_gateway(websocket_config(port));
    // a plugin putting the headers back does not open the tunnel either
    for path in ["/plain", "/off", "/rewritten"] {
        let (_s, head) = websocket_upgrade(&gw, path);
        assert!(head.starts_with("http/1.1 426"), "{path}: {head}");
        let sent = heads.recv_timeout(Duration::from_secs(5)).unwrap();
        assert!(!sent.contains("\r\nupgrade:"), "{path}: {sent}");
        assert!(!sent.contains("connection: upgrade"), "{path}: {sent}");
    }
}

// Verify the final HTTP response, including the interaction between body filters.
// The fixtures are small. A 64-byte test limit exercises the size checks.
fn filtered_json(plugins: Value, encodings: &[&str], bytes: Vec<u8>) -> (u16, Vec<u8>) {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    let enc = encodings
        .iter()
        .map(|v| format!("Content-Encoding: {v}\r\n"))
        .collect::<String>();
    let sender = thread::spawn(move || {
        let (mut s, _) = listener.accept().unwrap();
        s.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
        for line in BufReader::new(&s).lines() {
            if line.unwrap().is_empty() {
                break;
            }
        }
        write!(s,"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n{enc}Content-Length: {}\r\nConnection: close\r\n\r\n",bytes.len()).unwrap();
        s.write_all(&bytes).unwrap();
    });
    let gw = start_gateway(
        json!({"routes":[{"id":"body","uri":"/body","plugins":plugins,
        "upstream":{"nodes":{format!("127.0.0.1:{port}"):1}}}]}),
    );
    let r = client()
        .get(format!("{}/body", gw.base))
        .header("accept-encoding", "identity")
        .send()
        .unwrap();
    sender.join().unwrap();
    assert!(!r.headers().contains_key("content-encoding"));
    (r.status().as_u16(), r.bytes().unwrap().to_vec())
}

fn masking_plugins(extra: Value) -> Value {
    let mut config = json!({"data-masking":{"rules":[{"path":"$.alias"}]}});
    config
        .as_object_mut()
        .unwrap()
        .extend(extra.as_object().unwrap().clone());
    config
}
fn alias_rewrite() -> Value {
    json!({"response-rewrite":{"filters":[{"regex":"example","replace":"another"}]}})
}
fn alias_script() -> Value {
    json!({"script":{"timeout_ms":500,"source":"function body(r, text){ const d=JSON.parse(text); d.changed=true; return JSON.stringify(d); }"}})
}
fn br_fixture(bytes: &[u8]) -> Vec<u8> {
    let mut w = brotli::CompressorWriter::new(Vec::new(), 4096, 5, 22);
    w.write_all(bytes).unwrap();
    w.into_inner()
}
fn deflate_fixture(bytes: &[u8]) -> Vec<u8> {
    let mut w = flate2::write::ZlibEncoder::new(Vec::new(), flate2::Compression::default());
    w.write_all(bytes).unwrap();
    w.finish().unwrap()
}

#[test]
fn encoding_review_script_and_masking_decode_once() {
    let source = br#"{"alias":"example","n":1}"#;
    for (coding, bytes) in [
        ("br", br_fixture(source)),
        ("deflate", deflate_fixture(source)),
    ] {
        let (status, body) = filtered_json(masking_plugins(alias_script()), &[coding], bytes);
        assert_eq!(status, 200);
        assert_eq!(
            serde_json::from_slice::<Value>(&body).unwrap(),
            json!({"alias":"***","n":1,"changed":true})
        );
    }
}

#[test]
fn encoding_review_script_and_masking_refuse_unsupported() {
    let (status, body) = filtered_json(
        masking_plugins(alias_script()),
        &["unsupported"],
        b"fixture".to_vec(),
    );
    assert_eq!(status, 502);
    assert!(body.is_empty());
}

#[test]
fn encoding_review_rewrite_and_masking_discard_bad_gzip() {
    let (status, body) = filtered_json(
        masking_plugins(alias_rewrite()),
        &["gzip"],
        b"not gzip".to_vec(),
    );
    assert_eq!(status, 200);
    assert!(body.is_empty());
}

#[test]
fn encoding_review_literal_replacement_is_already_plain() {
    let plugins =
        masking_plugins(json!({"response-rewrite":{"body":r#"{"alias":"example","id":1}"#}}));
    let (status, body) = filtered_json(plugins, &["br"], br_fixture(b"{}"));
    assert_eq!(status, 200);
    assert_eq!(
        serde_json::from_slice::<Value>(&body).unwrap(),
        json!({"alias":"***","id":1})
    );
}

#[test]
fn encoding_review_masking_discards_incomplete_deflate() {
    let mut body = deflate_fixture(br#"{"alias":"example","id":1}"#);
    body.truncate(body.len() - 2);
    let (status, body) = filtered_json(masking_plugins(json!({})), &["deflate"], body);
    assert_eq!(status, 200);
    assert!(body.is_empty());
}

#[test]
fn encoding_review_repeated_encoding_fields_are_checked_together() {
    let (status, body) = filtered_json(
        masking_plugins(json!({})),
        &["identity", "unsupported"],
        b"fixture".to_vec(),
    );
    assert_eq!(status, 502);
    assert!(body.is_empty());
}

#[test]
fn encoding_review_script_limit_applies_to_decoded_bytes() {
    let mut plugins = alias_script();
    plugins["script"]["max_body_size"] = json!(64);
    let body = br_fixture(json!({"note":"a".repeat(128)}).to_string().as_bytes());
    assert!(body.len() < 64);
    let (_, out) = filtered_json(masking_plugins(plugins), &["br"], body);
    assert!(out.is_empty());
}

#[test]
fn encoding_review_rewrite_limit_applies_to_decoded_bytes() {
    let mut plugins = alias_rewrite();
    plugins["response-rewrite"]["max_resp_body_size"] = json!(64);
    let body = deflate_fixture(json!({"note":"a".repeat(128)}).to_string().as_bytes());
    assert!(body.len() < 64);
    let (_, out) = filtered_json(masking_plugins(plugins), &["deflate"], body);
    assert!(out.is_empty());
}

#[test]
fn encoding_review_exact_limit_and_regular_rewrite() {
    let mut plugins = alias_rewrite();
    plugins["response-rewrite"]["max_resp_body_size"] = json!(64);
    let input = json!({"alias":"example","note":"a".repeat(35)}).to_string();
    assert_eq!(input.len(), 64);
    let body = deflate_fixture(input.as_bytes());
    assert!(body.len() < 64);
    let (status, out) = filtered_json(plugins, &["deflate"], body);
    assert_eq!(status, 200);
    assert_eq!(
        serde_json::from_slice::<Value>(&out).unwrap(),
        json!({"alias":"another","note":"a".repeat(35)})
    );
}

#[test]
fn review154_preserves_json_number_tokens_in_selected_variables() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let gw = start_gateway(json!({"routes": [
        {"id": "set", "uri": "/set", "upstream": up, "plugins": {
            "degraphql": {"query": "mutation Set($input: Input!) { set(input: $input) { id } }",
                          "variables": ["input"]}
        }}
    ]}));
    let r = client()
        .post(format!("{}/set", gw.base))
        .body(r#"{"input":{"id":18446744073709551617,"price":0.1234567890123456789},"ignored":4}"#)
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let echo: Value = r.json().unwrap();
    let raw = echo["body"].as_str().unwrap();
    assert!(
        raw.contains("18446744073709551617")
            && raw.contains("0.1234567890123456789")
            && !raw.contains("ignored"),
        "{raw}"
    );
}

#[test]
fn review154_plain_graphql_replacement_has_no_stale_content_encoding() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let gw = start_gateway(json!({"routes": [
        {"id": "ping", "uri": "/ping", "upstream": up,
         "plugins": {"degraphql": {"query": "{ ping }"}}}
    ]}));
    let mut enc = flate2::write::GzEncoder::new(Vec::new(), flate2::Compression::fast());
    enc.write_all(b"{}").unwrap();
    let r = client()
        .post(format!("{}/ping?tag=1", gw.base))
        .header("Content-Encoding", "gzip")
        .body(enc.finish().unwrap())
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let echo: Value = r.json().unwrap();
    assert_eq!(echo["path"], "/ping?tag=1");
    assert_eq!(echo["body"], r#"{"query":"{ ping }"}"#);
    assert!(echo["headers"]["content-encoding"].is_null(), "{echo}");
}

#[test]
fn review_clickhouse_keeps_quoted_table_routes_available() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let sink = format!("http://127.0.0.1:{}", start_echo_upstream());
    let mut routes = Vec::new();
    let names = [
        "logs",
        "`odd name`",
        r#""events""#,
        r#""access log""#,
        r#""db"."metrics.v2""#,
    ];
    for (i, name) in names.iter().enumerate() {
        routes.push(json!({
            "id": format!("log{i}"),
            "uri": format!("/log{i}"),
            "upstream": up,
            "plugins": {"clickhouse-logger": {"endpoint_addr": sink, "logtable": name}}
        }));
    }
    let gw = start_gateway(json!({"routes":routes}));
    let c = client();
    let codes = names
        .iter()
        .enumerate()
        .map(|(i, _)| {
            c.get(format!("{}/log{i}", gw.base))
                .send()
                .unwrap()
                .status()
                .as_u16()
        })
        .collect::<Vec<_>>();
    assert_eq!(codes, vec![200; names.len()], "{names:?}");
}

#[test]
fn graphql_operations_choose_routes_and_flows() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let tag = |t: &str| json!({"proxy-rewrite": {"headers": {"set": {"x-route": t}}}});
    let gw = start_gateway(json!({
        "routes": [
            {"id": "users", "uri": "/graphql", "priority": 2, "upstream": up,
             "vars": [["graphql_operation", "==", "query"],
                      ["graphql_root_fields", "in", ["users", "__typename"]]],
             "plugins": tag("users")},
            {"id": "add", "uri": "/graphql", "priority": 1, "upstream": up,
             "vars": [["graphql_operation", "==", "mutation"], ["graphql_name", "==", "AddUser"]],
             "plugins": tag("add")},
            {"id": "default", "uri": "/graphql", "upstream": up, "plugins": tag("default")},
            {"id": "mocked", "uri": "/mocked", "upstream": up,
             "plugins": {"mocking": {"response_example": "$graphql_operation:$graphql_name"}}}
        ],
        "platform_flows": [
            {"id": "mutations", "uris": ["/graphql"], "vars": [["graphql_operation", "==", "mutation"]],
             "plugins": {"proxy-rewrite": {"headers": {"set": {"x-flow": "mutation"}}}}}
        ]
    }));
    let c = client();
    let url = format!("{}/graphql", gw.base);
    let post = |ct: &str, body: String| {
        let r = c
            .post(&url)
            .header("content-type", ct)
            .body(body.clone())
            .send()
            .unwrap();
        assert_eq!(r.status(), 200, "{body}");
        let echo: Value = r.json().unwrap();
        // the upstream gets the body as sent
        assert_eq!(echo["body"], body.as_str());
        echo["headers"].clone()
    };
    let json_query = |q: &str| json!({"query": q}).to_string();

    let h = post(
        "application/json",
        json_query("{ users { id } __typename }"),
    );
    assert_eq!(h["x-route"], "users");
    assert!(h.get("x-flow").is_none());
    // a root field the route does not allow
    let h = post("application/json", json_query("{ users { id } secret }"));
    assert_eq!(h["x-route"], "default");
    let b =
        json!({"query": "query L { users } mutation AddUser { add }", "operationName": "AddUser"});
    let h = post("application/json; charset=utf-8", b.to_string());
    assert_eq!(
        (&h["x-route"], &h["x-flow"]),
        (&json!("add"), &json!("mutation"))
    );
    let h = post("application/graphql", "mutation AddUser { add }".into());
    assert_eq!(h["x-route"], "add");
    // several operations and no name, or not GraphQL
    let h = post(
        "application/json",
        json_query("query A { users } query B { users }"),
    );
    assert_eq!(h["x-route"], "default");
    let h = post("text/plain", json_query("{ users }"));
    assert_eq!(h["x-route"], "default");

    // GET: the arguments
    let r = c
        .get(format!("{url}?query=%7Busers%7Bid%7D%7D"))
        .send()
        .unwrap();
    assert_eq!(r.json::<Value>().unwrap()["headers"]["x-route"], "users");
    // a POST that also names a query in its URL
    let r = c
        .post(format!("{url}?query=%7Bsecret%7D"))
        .header("content-type", "application/json")
        .body(json_query("{ users }"))
        .send()
        .unwrap();
    assert_eq!(r.json::<Value>().unwrap()["headers"]["x-route"], "default");

    // a chunked body is read too, and sent on whole
    let body = json_query("{ users }");
    let r = c
        .post(&url)
        .header("content-type", "application/json")
        .body(reqwest::blocking::Body::new(std::io::Cursor::new(
            body.clone(),
        )))
        .send()
        .unwrap();
    let echo: Value = r.json().unwrap();
    assert_eq!(
        (&echo["headers"]["x-route"], &echo["body"]),
        (&json!("users"), &json!(body))
    );

    // past the operation's limit the body is not read: the operation is unknown
    let big = json!({"query": "{ users }", "pad": "x".repeat(1 << 20)}).to_string();
    let h = post("application/json", big);
    assert_eq!(h["x-route"], "default");

    // a plugin reading the variables has the body read for them
    let r = c
        .post(format!("{}/mocked", gw.base))
        .header("content-type", "application/json")
        .body(json!({"query": "mutation M { m }"}).to_string())
        .send()
        .unwrap();
    assert_eq!(r.text().unwrap(), "mutation:M");
}

#[test]
fn degraphql_sends_rest_requests_as_graphql() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let gw = start_gateway(json!({"routes": [
        {"id": "user", "uri": "/api/users", "upstream": up, "plugins": {
            // as the console deploys an API under a context path
            "proxy-rewrite": {"regex_uri": ["^/api/(.*)", "/graphql"]},
            "key-auth": {"hide_credentials": true},
            "degraphql": {"query": "query($id: ID!) { user(id: $id) { name } }", "variables": ["id"]}
        }},
        {"id": "add", "uri": "/add", "upstream": up, "plugins": {
            "degraphql": {"query": "mutation Add($input: In!) { add(input: $input) { id } }",
                          "variables": ["input"], "operation_name": "Add"}
        }}
    ], "consumers": [{"username": "a", "plugins": {"key-auth": {"key": "k1"}}}]}));
    let c = client();

    let r = c
        .get(format!("{}/api/users?id=7&apikey=k1", gw.base))
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let echo: Value = r.json().unwrap();
    assert_eq!(echo["method"], "GET");
    assert_eq!(
        echo["path"],
        "/graphql?query=query%28%24id%3A%20ID%21%29%20%7B%20user%28id%3A%20%24id%29%20%7B%20name%20%7D%20%7D\
         &variables=%7B%22id%22%3A%227%22%7D"
    );

    let r = c
        .post(format!("{}/add", gw.base))
        .header("content-type", "text/plain")
        .body(r#"{"input": {"name": "x", "n": 2}, "other": 1}"#)
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    let echo: Value = r.json().unwrap();
    assert_eq!(echo["headers"]["content-type"], "application/json");
    let sent: Value = serde_json::from_str(echo["body"].as_str().unwrap()).unwrap();
    assert_eq!(
        sent,
        json!({"query": "mutation Add($input: In!) { add(input: $input) { id } }",
               "operationName": "Add", "variables": {"input": {"name": "x", "n": 2}}})
    );
    assert_eq!(
        echo["headers"]["content-length"],
        echo["body"].as_str().unwrap().len().to_string().as_str()
    );

    let r = c
        .post(format!("{}/add", gw.base))
        .body("nope")
        .send()
        .unwrap();
    assert_eq!(r.status(), 400);
    let r = c.put(format!("{}/add", gw.base)).send().unwrap();
    assert_eq!(r.status(), 405);
}

/// A SOAP service: answers each call with an envelope that echoes what it
/// received, or with a fault (status 500) when the call holds `fail`.
fn start_soap_upstream() -> u16 {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    thread::spawn(move || {
        for stream in listener.incoming().flatten() {
            thread::spawn(move || {
                let mut reader = BufReader::new(stream.try_clone().unwrap());
                let mut out = stream;
                let mut first = String::new();
                reader.read_line(&mut first).unwrap();
                let mut parts = first.split_whitespace();
                let method = parts.next().unwrap_or_default().to_string();
                let path = parts.next().unwrap_or_default().to_string();
                let (mut len, mut content_type, mut action) = (0, String::new(), String::new());
                let mut line = String::new();
                while reader.read_line(&mut line).unwrap_or(0) > 0 {
                    if line == "\r\n" {
                        break;
                    }
                    if let Some((k, v)) = line.split_once(':') {
                        match k.to_ascii_lowercase().as_str() {
                            "content-length" => len = v.trim().parse().unwrap_or(0),
                            "content-type" => content_type = v.trim().to_string(),
                            "soapaction" => action = v.trim().to_string(),
                            _ => {}
                        }
                    }
                    line.clear();
                }
                let mut body = vec![0; len];
                reader.read_exact(&mut body).unwrap();
                let body = String::from_utf8(body).unwrap();
                let esc = |s: &str| {
                    s.replace('&', "&amp;")
                        .replace('<', "&lt;")
                        .replace('>', "&gt;")
                };
                let (status, inner) = if body.contains("fail") {
                    (
                        "500 Internal Server Error",
                        "<soap:Fault><faultcode>soap:Server</faultcode><faultstring>boom</faultstring></soap:Fault>".to_string(),
                    )
                } else {
                    (
                        "200 OK",
                        format!(
                            "<m:Echo xmlns:m=\"urn:echo\"><m:method>{}</m:method><m:path>{}</m:path>\
                             <m:contentType>{}</m:contentType><m:action>{}</m:action>\
                             <m:received>{}</m:received></m:Echo>",
                            esc(&method),
                            esc(&path),
                            esc(&content_type),
                            esc(&action),
                            esc(&body)
                        ),
                    )
                };
                let answer = format!(
                    "<?xml version=\"1.0\" encoding=\"utf-8\"?>\
                     <soap:Envelope xmlns:soap=\"http://schemas.xmlsoap.org/soap/envelope/\">\
                     <soap:Body>{inner}</soap:Body></soap:Envelope>"
                );
                let _ = write!(
                    out,
                    "HTTP/1.1 {status}\r\ncontent-type: text/xml; charset=utf-8\r\ncontent-length: {}\r\nconnection: close\r\n\r\n{answer}",
                    answer.len()
                );
            });
        }
    });
    port
}

#[test]
fn rest_to_soap_and_xml_json_round_trip() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_soap_upstream()): 1}});
    let envelope = "<soap:Envelope xmlns:soap=\"http://schemas.xmlsoap.org/soap/envelope/\">\
        <soap:Body><GetUser><id>${$.id}</id><name>${$.name}</name><q>$arg_q</q></GetUser>\
        </soap:Body></soap:Envelope>";
    let gw = start_gateway(json!({"routes": [
        {"id": "users", "uri": "/api/users", "upstream": up, "plugins": {
            "proxy-rewrite": {"uri": "/ws"},
            "rest-to-soap": {"envelope": envelope, "soap_action": "urn:GetUser", "max_body_size": 256},
            "xml-json": {"unwrap_envelope": true}
        }},
        {"id": "ping", "uri": "/ping", "upstream": up, "plugins": {
            "rest-to-soap": {"envelope": "<Ping>$arg_q</Ping>", "soap_version": "1.2",
                             "soap_action": "urn:Ping"},
            "xml-json": {}
        }}
    ]}));
    let c = client();

    // JSON in, SOAP to the service, JSON out
    let r = c
        .post(format!("{}/api/users?q=x", gw.base))
        .header("content-type", "application/json")
        .header("soapaction", "urn:Other")
        .body(r#"{"id": "007", "name": "A&B"}"#)
        .send()
        .unwrap();
    assert_eq!(r.status(), 200);
    assert_eq!(r.headers()["content-type"], "application/json");
    let answer: Value = r.json().unwrap();
    let echo = &answer["Echo"];
    assert_eq!(echo["method"], "POST");
    assert_eq!(echo["path"], "/ws");
    assert_eq!(echo["contentType"], "text/xml; charset=utf-8");
    assert_eq!(echo["action"], "\"urn:GetUser\"");
    let received = echo["received"].as_str().unwrap();
    assert!(
        received.contains("<GetUser><id>007</id><name>A&amp;B</name><q>x</q></GetUser>"),
        "{received}"
    );

    // a GET without a body; SOAP 1.2; the whole document
    let r = c.get(format!("{}/ping?q=z", gw.base)).send().unwrap();
    assert_eq!(r.status(), 200);
    let answer: Value = r.json().unwrap();
    let echo = &answer["Envelope"]["Body"]["Echo"];
    assert_eq!(echo["method"], "POST");
    assert_eq!(echo["path"], "/ping");
    assert_eq!(
        echo["contentType"],
        "application/soap+xml; charset=utf-8; action=\"urn:Ping\""
    );
    assert_eq!(echo["action"], "");
    assert_eq!(echo["received"], "<Ping>z</Ping>");

    // a fault
    let r = c
        .post(format!("{}/api/users", gw.base))
        .body(r#"{"id": "fail"}"#)
        .send()
        .unwrap();
    assert_eq!(r.status(), 502);
    assert_eq!(
        r.json::<Value>().unwrap(),
        json!({"Fault": {"faultcode": "soap:Server", "faultstring": "boom"}})
    );

    // requests refused before the service is called
    let r = c
        .post(format!("{}/api/users", gw.base))
        .body("nope")
        .send()
        .unwrap();
    assert_eq!(r.status(), 400);
    let r = c
        .post(format!("{}/api/users", gw.base))
        .body(format!(r#"{{"id": "{}"}}"#, "x".repeat(300)))
        .send()
        .unwrap();
    assert_eq!(r.status(), 413);
}

/// The limit of the data-masking routes below, in bytes.
const MASK_LIMIT: usize = 64;

/// A JSON document of `len` bytes: `{"a":"<pad>"}`, the pad `x`s, or
/// letters gzip and Brotli barely shrink.
fn masking_doc(len: usize, incompressible: bool) -> Vec<u8> {
    let mut seed = 0x2545_f491_u32;
    let pad: String = (0..len - 8)
        .map(|_| {
            if !incompressible {
                return 'x';
            }
            seed = seed.wrapping_mul(1_103_515_245).wrapping_add(12_345);
            (b'a' + (seed >> 16) as u8 % 26) as char
        })
        .collect();
    format!(r#"{{"a":"{pad}"}}"#).into_bytes()
}

fn encode(encoding: &str, plain: &[u8]) -> Vec<u8> {
    use flate2::write::{DeflateEncoder, GzEncoder, ZlibEncoder};
    let level = flate2::Compression::default();
    match encoding {
        "plain" => plain.to_vec(),
        "gzip" | "x-gzip" => {
            let mut e = GzEncoder::new(Vec::new(), level);
            e.write_all(plain).unwrap();
            e.finish().unwrap()
        }
        "deflate-zlib" => {
            let mut e = ZlibEncoder::new(Vec::new(), level);
            e.write_all(plain).unwrap();
            e.finish().unwrap()
        }
        "deflate-raw" => {
            let mut e = DeflateEncoder::new(Vec::new(), level);
            e.write_all(plain).unwrap();
            e.finish().unwrap()
        }
        "br" => {
            let mut e = brotli::CompressorWriter::new(Vec::new(), 4096, 5, 22);
            e.write_all(plain).unwrap();
            e.into_inner()
        }
        other => panic!("{other}"),
    }
}

/// Answers `/<route>/<encoding>/<length|chunked>/<exact|over|big>` with a
/// JSON document of [`MASK_LIMIT`] bytes, one more, or four times as many
/// barely compressible, in that encoding, with a Content-Length or chunked.
fn start_encoding_upstream() -> u16 {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    thread::spawn(move || {
        for mut stream in listener.incoming().flatten() {
            thread::spawn(move || {
                let mut reader = BufReader::new(stream.try_clone().unwrap());
                let mut line = String::new();
                reader.read_line(&mut line).unwrap();
                let path = line.split(' ').nth(1).unwrap_or_default().to_string();
                loop {
                    let mut h = String::new();
                    if reader.read_line(&mut h).unwrap_or(0) == 0 || h == "\r\n" {
                        break;
                    }
                }
                let parts: Vec<&str> = path.split('/').collect();
                let (encoding, framing, kind) = (parts[2], parts[3], parts[4]);
                let plain = match kind {
                    "exact" => masking_doc(MASK_LIMIT, false),
                    "over" => masking_doc(MASK_LIMIT + 1, false),
                    _ => masking_doc(4 * MASK_LIMIT, true),
                };
                let body = encode(encoding, &plain);
                let mut head =
                    "HTTP/1.1 200 OK\r\ncontent-type: application/json\r\nconnection: close\r\n"
                        .to_string();
                if encoding != "plain" {
                    let name = encoding
                        .strip_prefix("deflate-")
                        .map_or(encoding, |_| "deflate");
                    head += &format!("content-encoding: {name}\r\n");
                }
                if framing == "length" {
                    head += &format!("content-length: {}\r\n\r\n", body.len());
                    let _ = stream.write_all(head.as_bytes());
                    let _ = stream.write_all(&body);
                } else {
                    head += "transfer-encoding: chunked\r\n\r\n";
                    let _ = stream.write_all(head.as_bytes());
                    let (a, b) = body.split_at(body.len() / 2);
                    for chunk in [a, b] {
                        let _ = write!(stream, "{:x}\r\n", chunk.len());
                        let _ = stream.write_all(chunk);
                        let _ = stream.write_all(b"\r\n");
                    }
                    let _ = stream.write_all(b"0\r\n\r\n");
                }
            });
        }
    });
    port
}

// data-masking takes the whole document within max_body_size, as received
// and once decoded, alone or after response-rewrite (#142). A longer
// Content-Length is refused before the headers go; a body found too long
// later is not sent. The metrics count each discard by reason.
#[test]
fn data_masking_bounds_the_received_and_the_decoded_document() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_encoding_upstream()): 1}});
    let masking = json!({"rules": [{"path": "$.a", "strategy": "partial", "visible_chars": 1}],
        "max_body_size": MASK_LIMIT});
    let gw = start_gateway(json!({"routes": [
        {"id": "mask", "uri": "/mask/*", "upstream": up, "plugins": {"data-masking": masking}},
        {"id": "seq", "uri": "/seq/*", "upstream": up, "plugins": {
            "data-masking": masking,
            "response-rewrite": {"filters": [{"regex": "x", "replace": "y", "options": "jo", "scope": "global"}]}
        }}
    ]}));
    let c = client();
    let mut expected: std::collections::BTreeMap<&str, f64> = Default::default();
    for route in ["mask", "seq"] {
        for encoding in [
            "plain",
            "gzip",
            "x-gzip",
            "br",
            "deflate-zlib",
            "deflate-raw",
        ] {
            for framing in ["length", "chunked"] {
                for kind in ["exact", "over", "big"] {
                    let case = format!("{route} {encoding} {framing} {kind}");
                    let compressed = encoding != "plain";
                    let declared_over =
                        framing == "length" && (kind == "big" || (kind == "over" && !compressed));
                    let why = match kind {
                        "exact" => None,
                        "over" if compressed => Some("decoded_too_large"),
                        _ => Some("too_large"),
                    };
                    let r = c
                        .get(format!("{}/{route}/{encoding}/{framing}/{kind}", gw.base))
                        .send()
                        .unwrap();
                    let status = r.status().as_u16();
                    assert!(r.headers().get("content-encoding").is_none(), "{case}");
                    let body = r.bytes().unwrap();
                    match why {
                        None => {
                            assert_eq!(status, 200, "{case}");
                            let doc: Value = serde_json::from_slice(&body).unwrap();
                            let a = doc["a"].as_str().unwrap();
                            // masked, after the rewrite on the seq route
                            let last = if route == "seq" { 'y' } else { 'x' };
                            assert_eq!(a.len(), MASK_LIMIT - 8, "{case}");
                            assert!(
                                a.ends_with(last) && a[..a.len() - 1].bytes().all(|b| b == b'*'),
                                "{case}: {a}"
                            );
                        }
                        Some(why) => {
                            assert_eq!(status, if declared_over { 502 } else { 200 }, "{case}");
                            if !declared_over {
                                assert!(body.is_empty(), "{case}: {body:?}");
                            }
                            *expected.entry(why).or_default() += 1.0;
                            let metrics = c.get(&gw.metrics).send().unwrap().text().unwrap();
                            for (why, n) in &expected {
                                let family = "fuseone_gw_response_body_discarded_total";
                                let got = sample(&metrics, family, &[("reason", why)]);
                                assert_eq!(got, Some(*n), "{case}: {why}");
                            }
                        }
                    }
                }
            }
        }
    }
    let metrics = c.get(&gw.metrics).send().unwrap().text().unwrap();
    for (why, n) in &expected {
        let got = sample(
            &metrics,
            "fuseone_gw_response_body_discarded_total",
            &[("reason", why)],
        );
        assert_eq!(got, Some(*n), "{why}");
    }
    assert!(sample(
        &metrics,
        "fuseone_gw_response_body_discarded_total",
        &[("reason", "undecodable")]
    )
    .is_none());
    // every buffer was given back
    assert!(
        metrics.contains("fuseone_gw_response_body_buffered_bytes 0\n"),
        "{metrics}"
    );
    let sizes = |stage| {
        let family = "fuseone_gw_response_body_size_bytes_count";
        sample(&metrics, family, &[("stage", stage)]).unwrap_or_default()
    };
    assert!(sizes("received") > 0.0 && sizes("decoded") > 0.0);
}

/// The route the backend publishes for an Event API endpoint
/// (tests/fixtures/event_api_route.json, compared with the deployer's output
/// in backend/internal/service), on the echo upstream.
fn event_api_route_config(upstream: u16) -> Value {
    let raw = std::fs::read_to_string(
        Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/event_api_route.json"),
    )
    .unwrap();
    let mut route: Value = serde_json::from_str(&raw).unwrap();
    route["id"] = json!("event-api-orders-produce");
    route["upstream"]["nodes"] = json!({format!("127.0.0.1:{upstream}"): 1});
    json!({
        "routes": [route],
        "consumers": [{"username": "alice", "plugins": {"key-auth": {"key": "alice-key"}}}]
    })
}

/// fuseone-gw sends the Event Gateway its key, resolved from its own
/// environment, and the consumer it authenticated: never the client's.
#[test]
fn event_api_route_sends_the_key_and_the_authenticated_consumer() {
    let key = "0123456789abcdef0123456789abcdef";
    let gw = gateway_with_env(
        event_api_route_config(start_echo_upstream()),
        &[],
        Stdio::inherit(),
        &[("FUSEONE_EVENT_GATEWAY_KEY", Path::new(key))],
    );

    let resp = client()
        .post(format!("{}/events/orders/produce", gw.base))
        .header("apikey", "alice-key")
        .header("x-consumer-username", "mallory")
        .header("x-fuseone-event-gateway-key", "forged")
        .body(r#"{"value":{"n":1}}"#)
        .send()
        .unwrap();
    assert_eq!(resp.status(), 200);
    let echo: Value = resp.json().unwrap();
    assert_eq!(echo["method"], "POST");
    assert_eq!(echo["path"], "/topics/orders/produce");
    assert_eq!(echo["headers"]["x-fuseone-event-gateway-key"], key);
    assert_eq!(echo["headers"]["x-consumer-username"], "alice");

    // Without a credential the request never reaches the Event Gateway.
    let resp = client()
        .post(format!("{}/events/orders/produce", gw.base))
        .header("x-consumer-username", "alice")
        .body(r#"{"value":{"n":1}}"#)
        .send()
        .unwrap();
    assert_eq!(resp.status(), 401);
}

/// A data plane without the key sends the unresolved reference, which the
/// Event Gateway refuses (event-gateway/internal/middleware/access_test.go).
#[test]
fn event_api_route_without_the_key_sends_no_value() {
    let gw = gateway_with_env(
        event_api_route_config(start_echo_upstream()),
        &[],
        Stdio::inherit(),
        &[],
    );
    let resp = client()
        .post(format!("{}/events/orders/produce", gw.base))
        .header("apikey", "alice-key")
        .body("{}")
        .send()
        .unwrap();
    assert_eq!(resp.status(), 200);
    let echo: Value = resp.json().unwrap();
    assert_eq!(
        echo["headers"]["x-fuseone-event-gateway-key"],
        "$ENV://FUSEONE_EVENT_GATEWAY_KEY"
    );
}

/// A consumer bound to a service (`_fuseone_service`), as the developer
/// portal issues them, is served on that service's routes alone, whatever
/// the routes' own plugins and however it authenticates.
#[test]
fn a_bound_consumer_is_served_on_its_service_alone() {
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let gw = start_gateway(json!({
        "services": [
            {"id": "orders", "upstream": up, "plugins": {"key-auth": {}}},
            {"id": "billing", "upstream": up, "plugins": {"key-auth": {}}},
            {"id": "reports", "upstream": up, "plugins": {"basic-auth": {}}}
        ],
        "routes": [
            {"id": "orders", "uri": "/orders", "service_id": "orders"},
            {"id": "billing", "uri": "/billing", "service_id": "billing"},
            {"id": "reports", "uri": "/reports", "service_id": "reports"},
            {"id": "loose", "uri": "/loose", "upstream": up, "plugins": {"key-auth": {}}}
        ],
        "consumer_groups": [{"id": "gold", "plugins": {
            "limit-count": {"count": 100, "time_window": 60}}}],
        "consumers": [
            {"username": "dev-orders", "group_id": "gold",
             "labels": {"_fuseone_service": "orders"}, "plugins": {
                "key-auth": {"key": "orders-key"},
                "basic-auth": {"username": "dev-orders", "password": "s3cret"}}},
            {"username": "ops", "group_id": "gold", "plugins": {"key-auth": {"key": "ops-key"}}}
        ]
    }));
    let c = client();
    let get = |path: &str, key: &str| {
        c.get(format!("{}{path}", gw.base))
            .header("apikey", key)
            .send()
            .unwrap()
    };
    let resp = get("/orders", "orders-key");
    assert_eq!(resp.status(), 200);
    let echo: Value = resp.json().unwrap();
    assert_eq!(echo["headers"]["x-consumer-username"], "dev-orders");
    for path in ["/billing", "/loose"] {
        let resp = get(path, "orders-key");
        assert_eq!(resp.status(), 403, "{path}");
        assert_eq!(
            resp.text().unwrap().trim(),
            r#"{"message":"The consumer is not allowed on this API"}"#
        );
    }
    let basic = c
        .get(format!("{}/reports", gw.base))
        .basic_auth("dev-orders", Some("s3cret"))
        .send()
        .unwrap();
    assert_eq!(
        basic.status(),
        403,
        "another credential of the same consumer"
    );
    for path in ["/orders", "/billing", "/loose"] {
        assert_eq!(
            get(path, "ops-key").status(),
            200,
            "{path}: an unbound consumer"
        );
    }
}

/// A route bound to an API deployment is decided by the plans of its API:
/// without a plan set and a lease, every call answers 503, and a CORS
/// preflight is answered by the gateway (by the route's cors plugin, or
/// bare), never proxied.
#[test]
fn a_plan_bound_route_never_proxies_an_undecided_call_or_a_preflight() {
    let mut config = base_config(start_echo_upstream());
    let binding = json!({"api_id": "00000000-0000-4000-8000-0000000000a1",
        "deployment_id": "00000000-0000-4000-8000-0000000000f1", "deployment_revision": 1});
    config["routes"] = json!([
        {"id": "bound", "uri": "/orders/*", "upstream_id": "u1", "plan_binding": binding},
        {"id": "bound-cors", "uri": "/cors/*", "upstream_id": "u1", "plan_binding": binding,
         "plugins": {"cors": {"allow_origins": "https://app.example"}}}
    ]);
    let gw = start_gateway(config);
    let c = client();
    let get = c
        .get(format!("{}/orders/1", gw.base))
        .header("apikey", "k")
        .send()
        .unwrap();
    assert_eq!(get.status(), 503);
    let preflight = |path: &str, with_method: bool| {
        let mut r = c
            .request(reqwest::Method::OPTIONS, format!("{}{path}", gw.base))
            .header("origin", "https://app.example");
        if with_method {
            r = r.header("access-control-request-method", "POST");
        }
        r.send().unwrap()
    };
    let bare = preflight("/orders/1", true);
    assert_eq!(bare.status(), 204, "a preflight reaches no upstream");
    assert!(bare.text().unwrap().is_empty());
    let cors = preflight("/cors/1", true);
    assert_eq!(cors.status(), 200);
    assert_eq!(
        cors.headers().get("access-control-allow-origin").unwrap(),
        "https://app.example"
    );
    assert!(cors.text().unwrap().is_empty());
    assert_eq!(
        preflight("/orders/1", false).status(),
        503,
        "not a preflight"
    );
}

#[test]
fn plan_refusals_keep_the_key_out_of_the_log_store() {
    let dir = tempfile::tempdir().unwrap();
    let store = start_log_store(dir.path(), free_port(), &["--flush-secs", "1"]);
    let flags = sending_to(&store.url, &["--log-store-environment", "prod"]);
    let up = json!({"nodes": {format!("127.0.0.1:{}", start_echo_upstream()): 1}});
    let gw = start_gateway_with(
        json!({"routes":[
            {"id":"broken","uri":"/broken","upstream":up,"plan_binding":{"deployment_revision":1}},
            {"id":"idle","uri":"/idle","upstream":up,"plan_binding":{
                "api_id":"00000000-0000-4000-8000-0000000000a1",
                "deployment_id":"00000000-0000-4000-8000-0000000000f1","deployment_revision":7}},
            {"id":"legacy","uri":"/legacy","upstream":up}
        ]}),
        &strs(&flags),
    );
    for (path, expected) in [
        ("broken", 503),
        ("idle", 503),
        ("absent", 404),
        ("legacy", 200),
    ] {
        let response = client()
            .get(format!("{}/{path}?q=blue&api%6Bey=fixture&n=2", gw.base))
            .send()
            .unwrap();
        assert_eq!(response.status(), expected, "{path}");
    }
    eventually("four records", || {
        log_store_records(&store.bucket).len() == 4
    });
    let mut uris: Vec<_> = log_store_records(&store.bucket)
        .into_iter()
        .map(|r| r.uri.unwrap())
        .collect();
    uris.sort();
    assert_eq!(
        uris,
        [
            "/absent?q=blue&n=2",
            "/broken?q=blue&n=2",
            "/idle?q=blue&n=2",
            "/legacy?q=blue&api%6Bey=fixture&n=2"
        ]
    );
    let mut decisions: Vec<(String, Option<Value>)> = log_store_records(&store.bucket)
        .into_iter()
        .map(|r| {
            let plan = r.plan.as_deref().map(|p| {
                assert!(!p.contains("fixture"), "the key in the decision: {p}");
                serde_json::from_str::<Value>(p).unwrap()
            });
            (r.route_id.unwrap_or_default(), plan)
        })
        .collect();
    decisions.sort_by(|a, b| a.0.cmp(&b.0));
    let kind = |v: &Option<Value>| {
        v.as_ref().map(|v| {
            (
                v["decision"].clone(),
                v["reason"].clone(),
                v["api_id"].clone(),
            )
        })
    };
    assert_eq!(
        decisions
            .iter()
            .map(|(r, p)| (r.as_str(), kind(p)))
            .collect::<Vec<_>>(),
        [
            ("", None),
            (
                "broken",
                Some((json!("unavailable"), json!("invalid_binding"), Value::Null))
            ),
            (
                "idle",
                Some((
                    json!("unavailable"),
                    json!("no_plan_set"),
                    json!("00000000-0000-4000-8000-0000000000a1")
                ))
            ),
            ("legacy", None),
        ]
    );
    let metrics = client().get(&gw.metrics).send().unwrap().text().unwrap();
    for line in [
        r#"fuseone_gw_plan_decisions_total{api="",decision="unavailable",environment="",plan=""} 1"#,
        r#"fuseone_gw_plan_decisions_total{api="00000000-0000-4000-8000-0000000000a1",decision="unavailable",environment="",plan=""} 1"#,
    ] {
        assert!(metrics.lines().any(|l| l == line), "{line}");
    }
}
