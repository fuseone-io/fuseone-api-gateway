//! End-to-end tests: run the gateway binary against an echo upstream and
//! check behavior over real sockets.

use serde_json::{json, Value};
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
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
                headers.insert(k, Value::String(v.trim().to_string()));
            }
        }
        let mut body = vec![0; content_length];
        if content_length > 0 && reader.read_exact(&mut body).is_err() {
            return;
        }
        let payload = json!({"method": method, "path": path, "headers": headers}).to_string();
        let response = format!(
            "HTTP/1.1 200 OK\r\ncontent-type: application/json\r\ncontent-length: {}\r\n\r\n{}",
            payload.len(),
            payload
        );
        if out.write_all(response.as_bytes()).is_err() {
            return;
        }
    }
}

fn free_port() -> u16 {
    TcpListener::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap()
        .port()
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
        .stdout(Stdio::null())
        .stderr(Stdio::inherit())
        .spawn()
        .unwrap();
    let deadline = Instant::now() + Duration::from_secs(10);
    while TcpStream::connect(("127.0.0.1", port)).is_err() {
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
            {"id": "unsupported", "uri": "/keycloak", "upstream_id": "u1",
             "plugins": {"authz-keycloak": {}}}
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
            .get(format!("{}/keycloak", gw.base))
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
    let metrics = c.get(&gw.metrics).send().unwrap().text().unwrap();
    assert!(
        metrics.contains(r#"fuseone_gw_requests_total{route="open",status="200"} 1"#),
        "{metrics}"
    );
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
