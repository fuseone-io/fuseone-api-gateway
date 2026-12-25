// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `forward-auth`: asks an external service whether to let the request
//! through, as APISIX 3.21's forward-auth does.
//!
//! The service gets the request's `X-Forwarded-*` headers, the configured
//! extra and client headers, and for POST the body. A 2xx answer lets the
//! request through with the service's `upstream_headers`; any other status
//! is sent back to the client with the service's body and `client_headers`.

use crate::plugins::{
    invalid, parse, BuildError, Consumers, IoFuture, Outcome, Plugin, PluginCtx, Reply, RequestInfo,
};
use crate::vars::Template;
use reqwest::header::{HeaderMap, HeaderName, HeaderValue};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::time::Duration;

const NAME: &str = "forward-auth";

fn yes() -> bool {
    true
}

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    uri: String,
    #[serde(default = "yes")]
    ssl_verify: bool,
    #[schemars(extend("enum" = ["GET", "POST"], "default" = "GET"))]
    request_method: Option<String>,
    #[serde(default)]
    request_headers: Vec<String>,
    #[serde(default)]
    extra_headers: serde_json::Map<String, Value>,
    #[serde(default)]
    upstream_headers: Vec<String>,
    #[serde(default)]
    client_headers: Vec<String>,
    timeout: Option<i64>,
    #[serde(default = "yes")]
    keepalive: bool,
    keepalive_timeout: Option<i64>,
    keepalive_pool: Option<i64>,
    #[serde(default)]
    allow_degradation: bool,
    status_on_error: Option<i64>,
    max_req_body_size: Option<i64>,
}

pub struct ForwardAuth {
    uri: reqwest::Url,
    post: bool,
    request_headers: Vec<String>,
    extra_headers: Vec<(String, Template)>,
    upstream_headers: Vec<String>,
    client_headers: Vec<String>,
    allow_degradation: bool,
    status_on_error: u16,
    max_req_body_size: usize,
    client: reqwest::Client,
}

fn header_name(n: &str) -> Result<HeaderName, BuildError> {
    HeaderName::from_bytes(n.as_bytes())
        .map_err(|_| invalid(NAME, format!("bad header name {n:?}")))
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

impl ForwardAuth {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let uri = reqwest::Url::parse(&c.uri)
            .ok()
            .filter(|u| matches!(u.scheme(), "http" | "https") && u.host().is_some())
            .ok_or_else(|| invalid(NAME, format!("uri {:?} is not an http(s) URL", c.uri)))?;
        let post = match c.request_method.as_deref() {
            None | Some("GET") => false,
            Some("POST") => true,
            Some(m) => {
                return Err(invalid(
                    NAME,
                    format!("request_method {m:?} is not GET or POST"),
                ))
            }
        };
        let timeout = ranged("timeout", c.timeout, 1, 60_000, 3000)?;
        let keepalive_timeout = ranged(
            "keepalive_timeout",
            c.keepalive_timeout,
            1000,
            i64::MAX,
            60_000,
        )?;
        let keepalive_pool = ranged("keepalive_pool", c.keepalive_pool, 1, i64::MAX, 5)?;
        let status_on_error = ranged("status_on_error", c.status_on_error, 200, 599, 403)? as u16;
        let max_req_body_size = ranged(
            "max_req_body_size",
            c.max_req_body_size,
            1,
            i64::MAX,
            64 << 20,
        )? as usize;
        for h in c
            .request_headers
            .iter()
            .chain(&c.upstream_headers)
            .chain(&c.client_headers)
        {
            header_name(h)?;
        }
        let mut extra_headers = Vec::new();
        for (k, v) in &c.extra_headers {
            header_name(k)?;
            let v = match v {
                Value::String(s) => s.clone(),
                Value::Number(n) => crate::lua::lua_number(n.as_f64().unwrap_or_default()),
                _ => {
                    return Err(invalid(
                        NAME,
                        format!("extra_headers.{k} must be a string or a number"),
                    ))
                }
            };
            extra_headers.push((k.clone(), Template::parse(&v)));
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
        Ok(ForwardAuth {
            uri,
            post,
            request_headers: c.request_headers,
            extra_headers,
            upstream_headers: c.upstream_headers,
            client_headers: c.client_headers,
            allow_degradation: c.allow_degradation,
            status_on_error,
            max_req_body_size,
            client,
        })
    }
}

/// Appends a header, skipping values that are not valid header values.
fn put(headers: &mut HeaderMap, name: &str, value: &str) {
    if let (Ok(k), Ok(v)) = (
        HeaderName::from_bytes(name.as_bytes()),
        HeaderValue::from_str(value),
    ) {
        headers.append(k, v);
    }
}

impl ForwardAuth {
    /// The headers sent to the auth service, in the order APISIX builds
    /// them; `request_headers` skip names already set (exact case, as the
    /// Lua table lookup does).
    fn auth_headers(&self, req: &RequestInfo, ctx: &PluginCtx) -> Vec<(String, String)> {
        let var = |n: &str| crate::vars::get(n, req, ctx).map(|v| v.into_owned());
        let mut h: Vec<(String, String)> = [
            ("X-Forwarded-Proto", var("scheme")),
            ("X-Forwarded-Method", Some(req.method.to_string())),
            ("X-Forwarded-Host", var("host")),
            ("X-Forwarded-Uri", var("request_uri")),
            ("X-Forwarded-For", Some(ctx.client_ip(req).to_string())),
        ]
        .into_iter()
        .filter_map(|(k, v)| Some((k.to_string(), v?)))
        .collect();
        if self.post {
            if let Some(v) = req.header("content-encoding") {
                h.push(("Content-Encoding".into(), v.to_string()));
            }
        }
        for (k, tpl) in &self.extra_headers {
            let (v, _) = tpl.resolve_req(req, ctx);
            h.retain(|(name, _)| name != k);
            h.push((k.clone(), v));
        }
        for name in &self.request_headers {
            if h.iter().any(|(k, _)| k == name) {
                continue;
            }
            if let Some(v) = req.header(name) {
                h.push((name.clone(), v.to_string()));
            }
        }
        h
    }

    async fn check(&self, req: &RequestInfo<'_>, ctx: &mut PluginCtx) -> Outcome {
        let mut headers = HeaderMap::new();
        for (k, v) in self.auth_headers(req, ctx) {
            put(&mut headers, &k, &v);
        }
        let mut call = self
            .client
            .request(
                if self.post {
                    reqwest::Method::POST
                } else {
                    reqwest::Method::GET
                },
                self.uri.clone(),
            )
            .headers(headers);
        if !self.post {
            // lua-resty-http frames a GET with an empty body
            call = call.header(reqwest::header::CONTENT_LENGTH, "0");
        }
        if self.post {
            match ctx.body(self.max_req_body_size) {
                Ok(body) => call = call.body(body.map(<[u8]>::to_vec).unwrap_or_default()),
                Err(e) => {
                    log::error!("{NAME}: failed to read request body: {e}");
                    return Outcome::Reply(Reply::status_page(413));
                }
            }
        }
        let answer = match call.send().await {
            Ok(res) => {
                let status = res.status().as_u16();
                let headers = res.headers().clone();
                res.bytes().await.map(|body| (status, headers, body))
            }
            Err(e) => Err(e),
        };
        let (status, headers, body) = match answer {
            Ok(a) => a,
            Err(e) if self.allow_degradation => {
                log::info!("{NAME}: auth service failed, letting the request through: {e}");
                for name in &self.upstream_headers {
                    ctx.set_request_header(name, &[]);
                }
                return Outcome::Continue;
            }
            Err(e) => {
                log::warn!("failed to process forward auth, err: {e}");
                return Outcome::Reply(Reply::status_page(self.status_on_error));
            }
        };
        let values = |name: &str| -> Vec<String> {
            headers
                .get_all(name)
                .iter()
                .filter_map(|v| v.to_str().ok().map(str::to_string))
                .collect()
        };
        if status >= 300 {
            let mut reply = Reply {
                status,
                headers: Vec::new(),
                body: String::from_utf8_lossy(&body).into_owned(),
            };
            for name in &self.client_headers {
                for v in values(name) {
                    reply.headers.push((name.clone(), v));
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
        for name in &self.upstream_headers {
            ctx.set_request_header(name, &values(name));
        }
        Outcome::Continue
    }
}

impl Plugin for ForwardAuth {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        2002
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
    fn request_body_limit(&self) -> Option<usize> {
        self.post.then_some(self.max_req_body_size)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{block_on, http_response, http_server, Req};
    use crate::plugins::RequestBody;
    use serde_json::json;

    fn run(conf: Value, req: &Req, ctx: &mut PluginCtx) -> Outcome {
        let p = ForwardAuth::from_conf(&conf).unwrap();
        block_on(p.access_io(&req.info(), ctx, &Consumers::default()))
    }

    fn reply(out: Outcome) -> Reply {
        match out {
            Outcome::Reply(r) => r,
            Outcome::Continue => panic!("expected a reply"),
        }
    }

    fn lines(raw: &str) -> Vec<String> {
        raw.split("\r\n").map(str::to_ascii_lowercase).collect()
    }

    #[test]
    fn the_service_gets_forwarded_headers_and_hands_out_upstream_headers() {
        let (addr, seen) = http_server(|_| http_response(200, &[("X-User-ID", "u1")], "ok"));
        let req = Req::get("/x?a=1")
            .header("x-token", "t")
            .header("x-other", "o");
        let mut ctx = PluginCtx::default();
        // earlier plugins (proxy-rewrite) set both; the service's answer wins
        ctx.set_headers.push(("x-user-id".into(), "spoof".into()));
        ctx.set_headers.push(("X-Missing".into(), "spoof".into()));
        let out = run(
            json!({"uri": format!("http://{addr}/auth?k=v"),
                "request_headers": ["X-Token"],
                "extra_headers": {"X-Route": "$route_id", "X-N": 5},
                "upstream_headers": ["X-User-ID", "X-Missing"]}),
            &req,
            &mut ctx,
        );
        assert!(matches!(out, Outcome::Continue));
        let seen = seen.lock().unwrap();
        let l = lines(&seen[0]);
        assert_eq!(l[0], "get /auth?k=v http/1.1");
        for want in [
            "x-forwarded-proto: http",
            "x-forwarded-method: get",
            "x-forwarded-host: api.example.com",
            "x-forwarded-uri: /x?a=1",
            "x-forwarded-for: 10.0.0.1",
            "x-token: t",
            "x-route: r1",
            "x-n: 5",
        ] {
            assert!(l.iter().any(|x| x == want), "{want} not in {l:?}");
        }
        assert!(!l.iter().any(|x| x.starts_with("x-other")));
        assert!(!l.iter().any(|x| x.starts_with("content-encoding")));
        // lua-resty-http frames a GET with an empty body
        assert!(l.iter().any(|x| x == "content-length: 0"));
        assert_eq!(
            ctx.set_headers,
            [("X-User-ID".to_string(), "u1".to_string())]
        );
        assert_eq!(ctx.remove_headers, ["X-Missing"]);
    }

    #[test]
    fn a_refusal_goes_back_to_the_client_with_its_body_and_client_headers() {
        let (addr, _) = http_server(|_| {
            http_response(
                401,
                &[
                    ("WWW-Authenticate", "Basic"),
                    ("X-Other", "o"),
                    ("Location", "/login"),
                ],
                "nope",
            )
        });
        let mut ctx = PluginCtx::default();
        let r = reply(run(
            json!({"uri": format!("http://{addr}/auth"),
                "client_headers": ["WWW-Authenticate", "Location"]}),
            &Req::get("/x"),
            &mut ctx,
        ));
        assert_eq!(r.status, 401);
        assert_eq!(r.body, "nope");
        // nginx's default_type, as in APISIX
        assert!(r
            .headers
            .contains(&("content-type".to_string(), "text/plain".to_string())));
        let names: Vec<_> = r
            .headers
            .iter()
            .map(|(k, _)| k.to_ascii_lowercase())
            .collect();
        assert!(names.contains(&"www-authenticate".to_string()));
        assert!(names.contains(&"location".to_string()));
        assert!(!names.contains(&"x-other".to_string()));
    }

    #[test]
    fn an_unreachable_service_answers_status_on_error_or_degrades() {
        // nothing listens on port 1
        let conf = json!({"uri": "http://127.0.0.1:1/auth", "upstream_headers": ["X-User"]});
        let mut ctx = PluginCtx::default();
        assert_eq!(
            reply(run(conf.clone(), &Req::get("/x"), &mut ctx)).status,
            403
        );

        let mut c = conf.clone();
        c["status_on_error"] = json!(503);
        assert_eq!(reply(run(c, &Req::get("/x"), &mut ctx)).status, 503);

        let mut c = conf;
        c["allow_degradation"] = json!(true);
        let mut ctx = PluginCtx::default();
        ctx.set_headers.push(("x-user".into(), "spoof".into()));
        let out = run(c, &Req::get("/x").header("x-user", "client"), &mut ctx);
        assert!(matches!(out, Outcome::Continue));
        assert!(ctx.set_headers.is_empty());
        assert_eq!(ctx.remove_headers, ["X-User"]);
    }

    #[test]
    fn a_slow_service_times_out() {
        let (addr, _) = http_server(|_| {
            std::thread::sleep(Duration::from_millis(400));
            http_response(200, &[], "")
        });
        let mut ctx = PluginCtx::default();
        let r = reply(run(
            json!({"uri": format!("http://{addr}/"), "timeout": 100}),
            &Req::get("/x"),
            &mut ctx,
        ));
        assert_eq!(r.status, 403);
    }

    #[test]
    fn post_sends_the_body_and_its_encoding() {
        let (addr, seen) = http_server(|_| http_response(200, &[], ""));
        let conf = json!({"uri": format!("http://{addr}/"), "request_method": "POST",
            "max_req_body_size": 8});
        assert_eq!(
            ForwardAuth::from_conf(&conf).unwrap().request_body_limit(),
            Some(8)
        );
        let req = Req::get("/x")
            .method("PUT")
            .header("content-encoding", "identity")
            .header("content-length", "5");
        let mut ctx = PluginCtx {
            request_body: Some(RequestBody {
                data: "hello".into(),
                complete: true,
                declared: Some(5),
            }),
            ..Default::default()
        };
        assert!(matches!(
            run(conf.clone(), &req, &mut ctx),
            Outcome::Continue
        ));
        let raw = seen.lock().unwrap()[0].clone();
        let l = lines(&raw);
        assert_eq!(l[0], "post / http/1.1");
        assert!(l.contains(&"content-encoding: identity".to_string()));
        assert!(l.contains(&"x-forwarded-method: put".to_string()));
        assert!(raw.ends_with("\r\n\r\nhello"));

        // over max_req_body_size: 413, the service is not asked
        ctx.request_body = Some(RequestBody {
            data: "hello world".into(),
            complete: true,
            declared: Some(11),
        });
        let r = reply(run(conf, &req, &mut ctx));
        assert_eq!(r.status, 413);
        assert_eq!(seen.lock().unwrap().len(), 1);
    }

    #[test]
    fn get_reads_no_body() {
        let p = ForwardAuth::from_conf(&json!({"uri": "http://a/"})).unwrap();
        assert_eq!(p.request_body_limit(), None);
    }

    #[test]
    fn bad_configurations_are_refused() {
        for conf in [
            json!({}),
            json!({"uri": "ftp://a/"}),
            json!({"uri": "/auth"}),
            json!({"uri": "http://a/", "request_method": "PUT"}),
            json!({"uri": "http://a/", "timeout": 0}),
            json!({"uri": "http://a/", "timeout": 60001}),
            json!({"uri": "http://a/", "status_on_error": 600}),
            json!({"uri": "http://a/", "keepalive_timeout": 999}),
            json!({"uri": "http://a/", "keepalive_pool": 0}),
            json!({"uri": "http://a/", "upstream_headers": ["bad header"]}),
            json!({"uri": "http://a/", "extra_headers": {"x": true}}),
        ] {
            assert!(ForwardAuth::from_conf(&conf).is_err(), "{conf}");
        }
    }
}
