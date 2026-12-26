// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `opa`: asks an Open Policy Agent server whether to let the request
//! through, as APISIX 3.21's opa plugin does.
//!
//! The policy gets `{"input": {type, request, var, [route], [service],
//! [consumer]}}` at `POST <host>/v1/data/<policy>` and answers `{"result":
//! {"allow": bool, "status_code"?, "reason"?, "headers"?}}`. A refusal goes
//! back to the client with the policy's status, reason and headers; an
//! allowed request takes the policy's `send_headers_upstream`.
//!
//! `with_route` sends the route as written. APISIX sends its internal copy,
//! with schema defaults filled in, the service's fields merged and the
//! consumer's plugins (credentials included); policies should read the
//! route's own fields (id, name, labels, service_id, ...).
//!
//! `with_consumer` sends the consumer's metadata only (see
//! [`CONSUMER_FIELDS`]). APISIX sends the consumer as written, its plugins
//! and their credentials included; a policy never needs a key or a secret.

use crate::plugins::security::request_validation::{decode_form, headers};
use crate::plugins::{
    invalid, parse, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{json, Map, Value};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

const NAME: &str = "opa";

/// The fields of the consumer a policy gets with `with_consumer`: who the
/// consumer is, never its plugins or their credentials.
pub const CONSUMER_FIELDS: &[&str] = &[
    "username",
    "desc",
    "group_id",
    "labels",
    "create_time",
    "update_time",
];

/// The consumer as a policy sees it: [`CONSUMER_FIELDS`] of the consumer as
/// written, and its name as `consumer_name` (APISIX's field).
fn consumer_input(c: &crate::plugins::Consumer) -> Value {
    let mut out = Map::new();
    if let Some(Value::Object(raw)) = c.raw.as_deref() {
        for field in CONSUMER_FIELDS {
            if let Some(v) = raw.get(*field) {
                out.insert((*field).to_string(), v.clone());
            }
        }
    }
    out.entry("username")
        .or_insert_with(|| Value::String(c.username.clone()));
    out.insert("consumer_name".into(), Value::String(c.username.clone()));
    Value::Object(out)
}

fn yes() -> bool {
    true
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    host: String,
    policy: String,
    #[serde(default = "yes")]
    ssl_verify: bool,
    timeout: Option<i64>,
    #[serde(default = "yes")]
    keepalive: bool,
    keepalive_timeout: Option<i64>,
    keepalive_pool: Option<i64>,
    send_headers_upstream: Option<Vec<String>>,
    #[serde(default)]
    with_route: bool,
    #[serde(default)]
    with_service: bool,
    #[serde(default)]
    with_consumer: bool,
}

pub struct Opa {
    endpoint: reqwest::Url,
    send_headers_upstream: Vec<String>,
    with_route: bool,
    with_service: bool,
    with_consumer: bool,
    client: reqwest::Client,
}

fn ranged(name: &str, v: Option<i64>, min: i64, max: i64, default: i64) -> Result<i64, BuildError> {
    let v = v.unwrap_or(default);
    if v < min || v > max {
        return Err(invalid(
            NAME,
            format!("{name} must be between {min} and {max}"),
        ));
    }
    Ok(v)
}

/// Lua truthiness: everything but nil and false.
fn truthy(v: Option<&Value>) -> bool {
    !matches!(v, None | Some(Value::Null) | Some(Value::Bool(false)))
}

/// A header value from the policy: `ngx.header[k] = v` takes strings,
/// numbers and arrays of them.
fn header_values(v: &Value) -> Vec<String> {
    match v {
        Value::String(s) => vec![s.clone()],
        Value::Number(n) => vec![crate::lua::lua_number(n.as_f64().unwrap_or_default())],
        Value::Array(items) => items.iter().flat_map(header_values).collect(),
        _ => Vec::new(),
    }
}

/// The request headers as opa finds them in APISIX: the client's, with the
/// identified consumer's headers (`attach_consumer`) and the changes of the
/// plugins that ran before, applied the way they reach the upstream.
fn current_headers(req: &RequestInfo, ctx: &PluginCtx) -> Value {
    let Value::Object(mut map) = headers(req) else {
        unreachable!("headers() is an object")
    };
    let set = |map: &mut Map<String, Value>, name: &str, value: &str| {
        map.insert(name.to_ascii_lowercase(), Value::String(value.to_string()));
    };
    for name in [
        "x-consumer-username",
        "x-credential-identifier",
        "x-consumer-custom-id",
    ] {
        map.remove(name);
    }
    if let Some(c) = ctx.consumer.as_deref() {
        set(&mut map, "x-consumer-username", &c.username);
        if let Some(id) = &c.custom_id {
            set(&mut map, "x-consumer-custom-id", id);
        }
    }
    for name in &ctx.remove_headers {
        map.remove(&name.to_ascii_lowercase());
    }
    for (name, value) in &ctx.set_headers {
        set(&mut map, name, value);
    }
    for (name, value) in &ctx.add_headers {
        let value = Value::String(value.clone());
        match map.entry(name.to_ascii_lowercase()) {
            serde_json::map::Entry::Vacant(e) => {
                e.insert(value);
            }
            serde_json::map::Entry::Occupied(mut e) => match e.get_mut() {
                Value::Array(values) => values.push(value),
                one => *one = Value::Array(vec![one.take(), value]),
            },
        }
    }
    Value::Object(map)
}

impl Opa {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let endpoint = reqwest::Url::parse(&format!("{}/v1/data/{}", c.host, c.policy))
            .ok()
            .filter(|u| matches!(u.scheme(), "http" | "https") && u.host().is_some())
            .ok_or_else(|| invalid(NAME, format!("host {:?} is not an http(s) URL", c.host)))?;
        let timeout = ranged("timeout", c.timeout, 1, 60_000, 3000)?;
        let keepalive_timeout = ranged(
            "keepalive_timeout",
            c.keepalive_timeout,
            1000,
            i64::MAX,
            60_000,
        )?;
        let keepalive_pool = ranged("keepalive_pool", c.keepalive_pool, 1, i64::MAX, 5)?;
        if c.send_headers_upstream.as_ref().is_some_and(Vec::is_empty) {
            return Err(invalid(NAME, "send_headers_upstream must not be empty"));
        }
        let client = reqwest::Client::builder()
            .timeout(Duration::from_millis(timeout as u64))
            .redirect(reqwest::redirect::Policy::none())
            .no_proxy()
            .danger_accept_invalid_certs(!c.ssl_verify)
            .pool_idle_timeout(Duration::from_millis(keepalive_timeout as u64))
            .pool_max_idle_per_host(if c.keepalive {
                keepalive_pool as usize
            } else {
                0
            })
            .build()
            .map_err(|e| invalid(NAME, e))?;
        Ok(Opa {
            endpoint,
            send_headers_upstream: c.send_headers_upstream.unwrap_or_default(),
            with_route: c.with_route,
            with_service: c.with_service,
            with_consumer: c.with_consumer,
            client,
        })
    }

    /// `helper.build_opa_input(conf, ctx, "http")`.
    fn input(&self, req: &RequestInfo, ctx: &PluginCtx) -> Value {
        let query = req
            .query
            .map(|q| decode_form(q.as_bytes()))
            .unwrap_or_else(|| json!({}));
        let port = ctx.server_addr.map(|a| a.port());
        let mut data = json!({
            "type": "http",
            "request": {
                "scheme": if req.https { "https" } else { "http" },
                "method": req.method,
                "host": req.host,
                "port": port,
                "path": req.path,
                "headers": current_headers(req, ctx),
                "query": query,
            },
            "var": {
                "server_addr": ctx.server_addr.map(|a| a.ip().to_string()),
                "server_port": port.map(|p| p.to_string()),
                "remote_addr": ctx.client_ip(req),
                "remote_port": ctx.remote_port.map(|p| p.to_string()),
                "timestamp": SystemTime::now()
                    .duration_since(UNIX_EPOCH)
                    .map_or(0, |d| d.as_secs()),
            },
        });
        let meta = ctx.route_meta.as_deref();
        if self.with_route {
            if let Some(route) = meta.and_then(|m| m.route.as_deref()) {
                data["route"] = route.clone();
            }
        }
        if self.with_consumer {
            if let Some(c) = ctx.consumer.as_deref() {
                data["consumer"] = consumer_input(c);
            }
        }
        if self.with_service {
            if let Some(service) = meta.and_then(|m| m.service.as_deref()) {
                data["service"] = service.clone();
            }
        }
        json!({ "input": data })
    }

    async fn check(&self, req: &RequestInfo<'_>, ctx: &mut PluginCtx) -> Outcome {
        let body = self.input(req, ctx).to_string();
        let answer = match self
            .client
            .post(self.endpoint.clone())
            .header(reqwest::header::CONTENT_TYPE, "application/json")
            .body(body)
            .send()
            .await
        {
            Ok(res) => res.bytes().await,
            Err(e) => Err(e),
        };
        // block by default when the decision is unavailable
        let body = match answer {
            Ok(b) => b,
            Err(e) => {
                log::error!("failed to process OPA decision, err: {e}");
                return Outcome::Reply(Reply::status_page(403));
            }
        };
        let Some(data) = crate::lua::cjson_decode(&body) else {
            log::error!("invalid response body: {}", String::from_utf8_lossy(&body));
            return Outcome::Reply(Reply::status_page(503));
        };
        let result = data.as_object().and_then(|d| d.get("result"));
        if !truthy(result) {
            log::error!("invalid OPA decision format: `result` field does not exist");
            return Outcome::Reply(Reply::status_page(503));
        }
        let Some(result) = result.and_then(Value::as_object) else {
            // indexing a non-table result raises in APISIX
            return Outcome::Reply(Reply::status_page(500));
        };
        let headers = result.get("headers").and_then(Value::as_object);
        if !truthy(result.get("allow")) {
            let status = result
                .get("status_code")
                .and_then(Value::as_f64)
                .map_or(403, |s| s as u16);
            let mut reply = match result.get("reason").filter(|r| truthy(Some(r))) {
                Some(reason) => Reply {
                    status,
                    headers: Vec::new(),
                    body: match reason {
                        Value::String(s) => s.clone(),
                        Value::Number(n) => crate::lua::lua_number(n.as_f64().unwrap_or_default()),
                        other => crate::lua::cjson_encode(other),
                    },
                },
                None => Reply::status_page(status),
            };
            for (k, v) in headers.into_iter().flatten() {
                reply
                    .headers
                    .retain(|(name, _)| !name.eq_ignore_ascii_case(k));
                for v in header_values(v) {
                    reply.headers.push((k.clone(), v));
                }
            }
            if !reply
                .headers
                .iter()
                .any(|(k, _)| k.eq_ignore_ascii_case("content-type"))
            {
                // nginx's default_type, as APISIX answers
                reply
                    .headers
                    .push(("content-type".into(), "text/plain".into()));
            }
            return Outcome::Reply(reply);
        }
        // the policy's values replace the client's; a header the policy
        // does not give is removed
        for name in &self.send_headers_upstream {
            let values = headers
                .and_then(|h| h.get(name))
                .map(header_values)
                .unwrap_or_default();
            ctx.set_request_header(name, &values);
        }
        Outcome::Continue
    }
}

impl Plugin for Opa {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        2001
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        // Runs through access_io.
        Outcome::Reply(Reply::status_page(500))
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
        Box::pin(self.check(req, ctx))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::engine::RouteMeta;
    use crate::plugins::testutil::{block_on, http_response, http_server, Req};
    use crate::plugins::Consumer;
    use serde_json::json;
    use std::sync::Arc;

    fn run(conf: Value, req: &Req, ctx: &mut PluginCtx) -> Outcome {
        let p = Opa::from_conf(&conf).unwrap();
        block_on(p.access_io(&req.info(), ctx, &Consumers::default()))
    }

    fn reply(out: Outcome) -> Reply {
        match out {
            Outcome::Reply(r) => r,
            Outcome::Continue => panic!("expected a reply"),
        }
    }

    /// An OPA server answering `result`; returns its address and the
    /// requests it got.
    fn opa(result: Value) -> (String, crate::plugins::testutil::Seen) {
        let body = json!({ "result": result }).to_string();
        http_server(move |_| http_response(200, &[("content-type", "application/json")], &body))
    }

    /// The JSON body of the n-th request the server got, and its request line.
    fn sent(seen: &crate::plugins::testutil::Seen, n: usize) -> (String, Value) {
        let seen = seen.lock().unwrap();
        let (head, body) = seen[n].split_once("\r\n\r\n").unwrap();
        (
            head.lines().next().unwrap().to_string(),
            serde_json::from_str(body).unwrap(),
        )
    }

    fn conn_ctx() -> PluginCtx {
        PluginCtx {
            server_addr: Some("172.20.0.5:9080".parse().unwrap()),
            remote_port: Some(51000),
            ..PluginCtx::default()
        }
    }

    #[test]
    fn the_policy_gets_the_request_as_input() {
        let (addr, seen) = opa(json!({"allow": true}));
        let req = Req::get("/orders/1?a=1&b&c=x&c=y&d=&e=%41+b")
            .method("POST")
            .header("x-token", "t")
            .header("accept", "a")
            .header("accept", "b");
        let mut ctx = conn_ctx();
        let out = run(
            json!({"host": format!("http://{addr}"), "policy": "gw/authz"}),
            &req,
            &mut ctx,
        );
        assert!(matches!(out, Outcome::Continue));
        let (line, body) = sent(&seen, 0);
        assert_eq!(line, "POST /v1/data/gw/authz HTTP/1.1");
        let input = &body["input"];
        assert_eq!(input["type"], "http");
        assert_eq!(
            input["request"],
            json!({
                "scheme": "http",
                "method": "POST",
                "host": "api.example.com",
                "port": 9080,
                "path": "/orders/1",
                "headers": {"x-token": "t", "accept": ["a", "b"]},
                "query": {"a": "1", "b": true, "c": ["x", "y"], "d": "", "e": "A b"},
            })
        );
        let var = &input["var"];
        assert_eq!(var["server_addr"], "172.20.0.5");
        assert_eq!(var["server_port"], "9080");
        assert_eq!(var["remote_addr"], "10.0.0.1");
        assert_eq!(var["remote_port"], "51000");
        assert!(var["timestamp"].as_u64().unwrap() > 1_700_000_000);
        for absent in ["route", "service", "consumer"] {
            assert!(input.get(absent).is_none(), "{absent} sent unasked");
        }
    }

    /// The headers as the request has them when opa runs: earlier plugins'
    /// changes, and the identified consumer's headers (APISIX's
    /// attach_consumer), in place of what the client sent under those names.
    #[test]
    fn the_headers_are_the_request_as_opa_finds_it() {
        let (addr, seen) = opa(json!({"allow": true}));
        let mut ctx = conn_ctx();
        ctx.set_headers.push(("x-set".into(), "by-plugin".into()));
        ctx.remove_headers.push("x-gone".into());
        let mut consumer = Consumer::new("alice");
        consumer.custom_id = Some("c-1".into());
        ctx.consumer = Some(Arc::new(consumer));
        run(
            json!({"host": format!("http://{addr}"), "policy": "p"}),
            &Req::get("/x")
                .header("x-gone", "1")
                .header("x-consumer-username", "mallory")
                .header("x-credential-identifier", "spoof"),
            &mut ctx,
        );
        let (_, body) = sent(&seen, 0);
        assert_eq!(
            body["input"]["request"]["headers"],
            json!({"x-set": "by-plugin", "x-consumer-username": "alice",
                "x-consumer-custom-id": "c-1"})
        );
    }

    #[test]
    fn route_service_and_consumer_are_sent_when_asked() {
        let (addr, seen) = opa(json!({"allow": true}));
        let mut ctx = conn_ctx();
        ctx.route_meta = Some(Arc::new(RouteMeta {
            route: Some(Arc::new(json!({"id": "r1", "uri": "/orders/*"}))),
            service: Some(Arc::new(json!({"id": "s1", "name": "orders"}))),
            ..RouteMeta::default()
        }));
        let mut consumer = Consumer::new("alice");
        consumer.raw = Some(Arc::new(
            json!({"username": "alice", "plugins": {"key-auth": {"key": "k"}}}),
        ));
        ctx.consumer = Some(Arc::new(consumer));
        run(
            json!({"host": format!("http://{addr}"), "policy": "p",
                "with_route": true, "with_service": true, "with_consumer": true}),
            &Req::get("/orders/1"),
            &mut ctx,
        );
        let (_, body) = sent(&seen, 0);
        let input = &body["input"];
        assert_eq!(input["route"], json!({"id": "r1", "uri": "/orders/*"}));
        assert_eq!(input["service"], json!({"id": "s1", "name": "orders"}));
        assert_eq!(
            input["consumer"],
            json!({"username": "alice", "consumer_name": "alice"})
        );
    }

    #[test]
    fn an_allowed_request_takes_the_policy_headers_upstream() {
        let (addr, _) =
            opa(json!({"allow": true, "headers": {"X-User": "u1", "X-Roles": ["a", "b"]}}));
        let mut ctx = conn_ctx();
        let out = run(
            json!({"host": format!("http://{addr}"), "policy": "p",
                "send_headers_upstream": ["X-User", "X-Roles", "X-Missing"]}),
            &Req::get("/x").header("x-missing", "spoofed"),
            &mut ctx,
        );
        assert!(matches!(out, Outcome::Continue));
        assert_eq!(
            ctx.set_headers,
            [
                ("X-User".to_string(), "u1".to_string()),
                ("X-Roles".to_string(), "a".to_string())
            ]
        );
        assert_eq!(ctx.add_headers, [("X-Roles".to_string(), "b".to_string())]);
        // the client's own value does not reach the upstream
        assert_eq!(ctx.remove_headers, ["X-Missing"]);
    }

    #[test]
    fn a_refusal_carries_the_policy_status_reason_and_headers() {
        let (addr, _) = opa(json!({"allow": false, "status_code": 401,
            "reason": "no token", "headers": {"WWW-Authenticate": "Bearer"}}));
        let r = reply(run(
            json!({"host": format!("http://{addr}"), "policy": "p"}),
            &Req::get("/x"),
            &mut conn_ctx(),
        ));
        assert_eq!(r.status, 401);
        assert_eq!(r.body, "no token");
        assert!(r
            .headers
            .contains(&("WWW-Authenticate".to_string(), "Bearer".to_string())));
        assert!(r
            .headers
            .contains(&("content-type".to_string(), "text/plain".to_string())));

        // a structured reason goes as JSON; without one, the status page
        let (addr, _) = opa(json!({"allow": false, "reason": {"why": ["a"]}}));
        let r = reply(run(
            json!({"host": format!("http://{addr}"), "policy": "p"}),
            &Req::get("/x"),
            &mut conn_ctx(),
        ));
        assert_eq!((r.status, r.body.as_str()), (403, r#"{"why":["a"]}"#));
        let (addr, _) = opa(json!({"allow": false}));
        let r = reply(run(
            json!({"host": format!("http://{addr}"), "policy": "p"}),
            &Req::get("/x"),
            &mut conn_ctx(),
        ));
        assert_eq!(r, Reply::status_page(403));
    }

    #[test]
    fn no_decision_means_no_access() {
        // OPA down: 403, as APISIX blocks by default
        let down = {
            let l = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
            l.local_addr().unwrap().to_string()
        };
        let r = reply(run(
            json!({"host": format!("http://{down}"), "policy": "p", "timeout": 500}),
            &Req::get("/x"),
            &mut conn_ctx(),
        ));
        assert_eq!(r, Reply::status_page(403));
        // an answer that is not a decision: 503
        for body in ["not json", r#"{"other": 1}"#, r#"{"result": false}"#] {
            let (addr, _) = http_server(move |_| http_response(200, &[], body));
            let r = reply(run(
                json!({"host": format!("http://{addr}"), "policy": "p"}),
                &Req::get("/x"),
                &mut conn_ctx(),
            ));
            assert_eq!(r, Reply::status_page(503), "{body}");
        }
    }

    #[test]
    fn the_configuration_is_checked() {
        for bad in [
            json!({"policy": "p"}),
            json!({"host": "http://opa"}),
            json!({"host": "http://opa", "policy": "p", "timeout": 0}),
            json!({"host": "http://opa", "policy": "p", "timeout": 60001}),
            json!({"host": "http://opa", "policy": "p", "keepalive_timeout": 999}),
            json!({"host": "http://opa", "policy": "p", "keepalive_pool": 0}),
            json!({"host": "http://opa", "policy": "p", "send_headers_upstream": []}),
            json!({"host": "opa:8181", "policy": "p"}),
        ] {
            assert!(Opa::from_conf(&bad).is_err(), "{bad}");
        }
        assert!(Opa::from_conf(&json!({"host": "https://opa:8181", "policy": "a/b"})).is_ok());
    }

    #[test]
    fn review_consumer_is_metadata_only() {
        let mut ctx = conn_ctx();
        let mut c = Consumer::new("example");
        c.raw = Some(Arc::new(
            json!({"username":"example","plugins":{"key-auth":{"key":"fixture-only"}}}),
        ));
        ctx.consumer = Some(Arc::new(c));
        let p = Opa::from_conf(
            &json!({"host":"http://example.invalid","policy":"p","with_consumer":true}),
        )
        .unwrap();
        let data = p.input(&Req::get("/").info(), &ctx);
        assert_eq!(data["input"]["consumer"]["consumer_name"], "example");
        assert!(!data["input"]["consumer"]
            .to_string()
            .contains("fixture-only"));
    }

    #[test]
    fn the_consumer_keeps_its_metadata() {
        let mut ctx = conn_ctx();
        let mut c = Consumer::new("acme");
        c.raw = Some(Arc::new(json!({"username": "acme", "desc": "partner",
            "group_id": "gold", "labels": {"tier": "gold"},
            "plugins": {"basic-auth": {"username": "acme", "password": "pw"}}})));
        ctx.consumer = Some(Arc::new(c));
        let p = Opa::from_conf(
            &json!({"host": "http://example.invalid", "policy": "p", "with_consumer": true}),
        )
        .unwrap();
        let data = p.input(&Req::get("/").info(), &ctx);
        assert_eq!(
            data["input"]["consumer"],
            json!({"username": "acme", "consumer_name": "acme", "desc": "partner",
                "group_id": "gold", "labels": {"tier": "gold"}})
        );
    }

    #[test]
    fn oidc_fallback_preserves_verified_identity_and_clears_claims_for_opa() {
        use crate::plugins::auth::oidc_jwt::OidcJwt;

        let mut consumers = Consumers::default();
        consumers.add("guest");
        let mut ctx = conn_ctx();
        ctx.consumer = Some(consumers.add("member"));
        ctx.set_request_header("x-user-id", &["old".into(), "second".into()]);
        let req = Req::get("/").header("X-User-ID", "client-input");
        let oidc = OidcJwt::from_conf(&json!({"provider":"keycloak",
            "issuer":"https://issuer.invalid", "anonymous_consumer":"guest",
            "claims_to_headers":{"X-User-ID":"sub"}}))
        .unwrap();
        assert_eq!(
            block_on(oidc.access_io(&req.info(), &mut ctx, &consumers)),
            Outcome::Continue
        );
        let p = Opa::from_conf(
            &json!({"host":"http://example.invalid","policy":"p","with_consumer":true}),
        )
        .unwrap();
        let data = p.input(&req.info(), &ctx);
        assert_eq!(data["input"]["consumer"]["consumer_name"], "member");
        let headers = &data["input"]["request"]["headers"];
        assert_eq!(headers["x-consumer-username"], "member");
        assert!(headers.get("x-user-id").is_none());
    }
}
