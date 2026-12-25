// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `skywalking-logger`: sends log entries in batches to a SkyWalking OAP
//! (`POST /v3/logs`), as APISIX 3.21's skywalking-logger does: each entry
//! carries the log as a JSON string, the service names, the request's URI as
//! the endpoint and, from the `sw8` header, the trace it belongs to.
//!
//! Deliberate differences: APISIX speaks plain HTTP even to an `https`
//! endpoint, and fails without a port in endpoint_addr; fuseone-gw uses TLS
//! there, and the scheme's default port.

use super::batch::{Backlog, BatchConf, Batcher, Sink, SinkFuture};
use super::logger::Logger;
use super::{hostname, var_text, BatchedLogger};
use crate::plugins::{invalid, parse, BuildError, PluginCtx, RequestInfo};
use base64::Engine;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{json, Value};
use std::sync::Arc;
use std::time::Duration;

const NAME: &str = "skywalking-logger";
static BACKLOG: Backlog = Backlog::new();

/// The configuration's JSON Schema: its own fields, the logger's and
/// the batch's.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::merged([
        crate::plugins::schema::of::<Conf>(),
        super::logger::schema(),
        super::batch::schema(),
    ])
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    endpoint_addr: String,
    service_name: Option<String>,
    service_instance_name: Option<String>,
    timeout: Option<i64>,
}

/// nginx's `decode_base64url`: URL-safe alphabet, stops at `=`, fails on
/// anything else outside the alphabet or a length that cannot be base64.
fn decode_base64url(s: &str) -> Option<Vec<u8>> {
    let s = s.split('=').next().unwrap_or_default();
    if s.len() % 4 == 1 {
        return None;
    }
    let engine = base64::engine::GeneralPurpose::new(
        &base64::alphabet::URL_SAFE,
        base64::engine::GeneralPurposeConfig::new()
            .with_decode_allow_trailing_bits(true)
            .with_decode_padding_mode(base64::engine::DecodePaddingMode::RequireNone),
    );
    engine.decode(s).ok()
}

/// Lua's `tonumber` for the span id: an integer or a decimal number.
fn lua_number(s: &str) -> Option<Value> {
    if let Ok(n) = s.parse::<i64>() {
        return Some(Value::from(n));
    }
    s.parse::<f64>()
        .ok()
        .filter(|f| f.is_finite())
        .map(super::number)
}

/// The trace context of an `sw8` header:
/// `1-TRACEID-SEGMENTID-SPANID-PARENT_SERVICE-PARENT_INSTANCE-PARENT_ENDPOINT-IPPORT`.
fn trace_context(sw8: &str) -> Option<Value> {
    let ids: Vec<&str> = sw8.split('-').collect();
    if ids.len() != 8 {
        log::warn!("failed to parse trace_context header: {sw8}");
        return None;
    }
    let text = |s: &str| {
        decode_base64url(s).map(|b| Value::from(String::from_utf8_lossy(&b).into_owned()))
    };
    let mut ctx = serde_json::Map::new();
    if let Some(v) = text(ids[1]) {
        ctx.insert("traceId".into(), v);
    }
    if let Some(v) = text(ids[2]) {
        ctx.insert("traceSegmentId".into(), v);
    }
    if let Some(v) = lua_number(ids[3]) {
        ctx.insert("spanId".into(), v);
    }
    Some(Value::Object(ctx))
}

fn envelope(service: String, instance: String) -> super::Envelope {
    Box::new(move |log: Value, req: &RequestInfo, ctx: &PluginCtx| {
        let mut entry = json!({
            "body": {"json": {"json": log.to_string()}},
            "service": service,
            "serviceInstance": instance,
        });
        if let Some(uri) = var_text("uri", req, ctx) {
            entry["endpoint"] = Value::from(uri);
        }
        if let Some(tc) = req.header("sw8").and_then(trace_context) {
            entry["traceContext"] = tc;
        }
        entry
    })
}

struct SkywalkingSink {
    url: reqwest::Url,
    host: String,
    port: u16,
    client: reqwest::Client,
}

impl Sink for SkywalkingSink {
    fn send<'a>(&'a self, entries: &'a [Value], _: usize) -> SinkFuture<'a> {
        Box::pin(async move {
            let (host, port) = (&self.host, self.port);
            let res = self
                .client
                .post(self.url.clone())
                .header("host", host.as_str())
                .header("content-type", "application/json")
                .body(Value::from(entries.to_vec()).to_string())
                .send()
                .await
                .map_err(|e| format!("error while sending data to [{host}] port[{port}] {e}"))?;
            let status = res.status().as_u16();
            if status >= 400 {
                let body = res.text().await.unwrap_or_default();
                return Err(format!(
                    "server returned status code[{status}] host[{host}] port[{port}] body[{body}]"
                ));
            }
            Ok(())
        })
    }
}

pub struct SkywalkingLogger;

impl SkywalkingLogger {
    pub fn from_conf(conf: &Value) -> Result<BatchedLogger, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let endpoint = reqwest::Url::parse(&c.endpoint_addr)
            .ok()
            .filter(|u| matches!(u.scheme(), "http" | "https") && u.host().is_some())
            .ok_or_else(|| {
                invalid(
                    NAME,
                    format!("endpoint_addr {:?} is not an http(s) URL", c.endpoint_addr),
                )
            })?;
        let timeout = c.timeout.unwrap_or(3);
        if timeout < 1 {
            return Err(invalid(NAME, "timeout must be at least 1"));
        }
        let host = endpoint.host_str().unwrap_or_default().to_string();
        let port = endpoint.port_or_known_default().unwrap_or(80);
        // The OAP's log endpoint, whatever path endpoint_addr has.
        let mut url = endpoint.clone();
        url.set_path("/v3/logs");
        url.set_query(None);
        let client = reqwest::Client::builder()
            .timeout(Duration::from_secs(timeout as u64))
            .redirect(reqwest::redirect::Policy::none())
            .no_proxy()
            .build()
            .map_err(|e| invalid(NAME, e))?;
        let mut instance = c
            .service_instance_name
            .unwrap_or_else(|| "APISIX Instance Name".into());
        if instance == "$hostname" {
            instance = hostname().to_string();
        }
        Ok(BatchedLogger {
            name: NAME,
            priority: 408,
            logger: Logger::from_conf(NAME, conf)?,
            batcher: Batcher::new(
                BatchConf::from_conf(NAME, "skywalking logger", conf)?,
                Arc::new(SkywalkingSink {
                    url,
                    host,
                    port,
                    client,
                }),
                &BACKLOG,
            ),
            original: false,
            envelope: Some(envelope(
                c.service_name.unwrap_or_else(|| "APISIX".into()),
                instance,
            )),
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{http_response, http_server, Req};

    #[test]
    fn sw8_is_decoded_as_nginx_does() {
        // "abc" and "seg" base64url, unpadded and padded
        let tc = trace_context("1-YWJj-c2VnMQ==-3-c3Zj-aW5z-L3A=-MTI3LjAuMC4xOjgw").unwrap();
        assert_eq!(
            tc,
            json!({"traceId": "abc", "traceSegmentId": "seg1", "spanId": 3})
        );
        // '+' and '/' are not base64url: no trace id; a span id that is no number
        let tc = trace_context("1-YW+j-c2Vn-x-a-b-c-d").unwrap();
        assert_eq!(tc, json!({"traceSegmentId": "seg"}));
        assert_eq!(trace_context("1-YWJj-c2Vn-3"), None);
        assert_eq!(decode_base64url("YWJjZ"), None);
        assert_eq!(lua_number("1.5"), Some(json!(1.5)));
    }

    #[test]
    fn entries_wrap_the_log_as_a_json_string() {
        let wrap = envelope("svc".into(), "inst".into());
        let req = Req::get("/orders/7?x=1").header("sw8", "1-YWJj-c2Vn-0-a-b-c-d");
        let ctx = PluginCtx::default();
        let entry = wrap(json!({"route_id": "r1"}), &req.info(), &ctx);
        assert_eq!(
            entry,
            json!({
                "body": {"json": {"json": "{\"route_id\":\"r1\"}"}},
                "service": "svc",
                "serviceInstance": "inst",
                "endpoint": "/orders/7",
                "traceContext": {"traceId": "abc", "traceSegmentId": "seg", "spanId": 0},
            })
        );
        let entry = wrap(json!({}), &Req::get("/").info(), &ctx);
        assert!(entry.get("traceContext").is_none());
    }

    #[tokio::test]
    async fn batches_go_to_v3_logs_as_an_array() {
        let (addr, seen) = http_server(|_| http_response(200, &[], ""));
        let port: u16 = addr.rsplit(':').next().unwrap().parse().unwrap();
        let sink = SkywalkingSink {
            url: reqwest::Url::parse(&format!("http://{addr}/v3/logs")).unwrap(),
            host: "127.0.0.1".into(),
            port,
            client: reqwest::Client::new(),
        };
        sink.send(&[json!({"a": 1})], 1).await.unwrap();
        let raw = seen.lock().unwrap()[0].to_ascii_lowercase();
        assert!(raw.starts_with("post /v3/logs http/1.1\r\n"), "{raw}");
        assert!(raw.contains("\r\nhost: 127.0.0.1\r\n"), "{raw}");
        assert!(raw.contains("\r\ncontent-type: application/json\r\n"));
        assert!(raw.ends_with("\r\n\r\n[{\"a\":1}]"), "{raw}");
    }

    #[test]
    fn configuration() {
        let ok = SkywalkingLogger::from_conf(&json!({
            "endpoint_addr": "http://oap:12800",
            "service_instance_name": "$hostname",
        }));
        assert!(ok.is_ok());
        for bad in [
            json!({}),
            json!({"endpoint_addr": "oap:12800"}),
            json!({"endpoint_addr": "http://oap", "timeout": 0}),
            json!({"endpoint_addr": "http://oap", "batch_max_size": 0}),
        ] {
            assert!(SkywalkingLogger::from_conf(&bad).is_err(), "{bad}");
        }
    }
}
