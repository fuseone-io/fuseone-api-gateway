//! `fuseone-gw logs`: the log store's own process, apart from the data
//! planes. `serve` answers queries over HTTP (and compacts, unless told
//! not to); `compact` only compacts. Both read the bucket and keep nothing
//! else: run as many as the load needs.
//!
//! ```text
//! GET /v1/logs?environment=prod&from=...&to=...&route_id=...&status=5xx&q=...&limit=100&cursor=...
//! GET /v1/environments
//! GET /healthz
//! ```

use std::time::Duration;

use log::{error, info};
use serde_json::{json, Value};

use crate::logstore::bucket::Bucket;
use crate::logstore::compact::{self, Config as CompactConfig};
use crate::logstore::layout::{self, parse_time, HOUR_NS};
use crate::logstore::query::{self, Query};
use crate::logstore::record::Record;
use crate::metrics::metrics;

pub const DEFAULT_LIMIT: usize = 100;
pub const MAX_LIMIT: usize = 1000;

/// The query API.
pub struct Api {
    pub bucket: Bucket,
    /// Bearer token the callers must send, when set.
    pub token: Option<String>,
    /// Environment of queries that name none.
    pub environment: String,
    /// Widest time range of a query.
    pub max_range: Duration,
}

/// A reply: status and JSON body.
pub type Reply = (u16, Value);

fn bad(msg: impl Into<String>) -> Reply {
    (400, json!({"error": msg.into()}))
}

impl Api {
    /// Answers a request.
    pub async fn handle(
        &self,
        method: &str,
        path: &str,
        query: Option<&str>,
        authorization: Option<&str>,
    ) -> Reply {
        if path == "/healthz" {
            return (200, json!({"status": "ok"}));
        }
        if let Some(token) = &self.token {
            let given = authorization
                .and_then(|a| a.strip_prefix("Bearer "))
                .unwrap_or("");
            if !constant_time_eq(given.as_bytes(), token.as_bytes()) {
                return (401, json!({"error": "missing or wrong bearer token"}));
            }
        }
        if method != "GET" {
            return (405, json!({"error": "only GET"}));
        }
        match path {
            "/v1/logs" => self.logs(query.unwrap_or("")).await,
            "/v1/environments" => match compact::environments(&self.bucket).await {
                Ok(envs) => (200, json!({ "environments": envs })),
                Err(e) => failed(e),
            },
            _ => (404, json!({"error": "not found"})),
        }
    }

    async fn logs(&self, qs: &str) -> Reply {
        let q = match parse_query(qs, &self.environment, layout_now(), self.max_range) {
            Ok(q) => q,
            Err(e) => return bad(e),
        };
        match query::run(&self.bucket, &q).await {
            Ok(page) => (
                200,
                json!({
                    "records": page.records.iter().map(to_json).collect::<Vec<_>>(),
                    "next_cursor": page.next.map(|(t, id)| cursor(t, id)),
                    "scanned": page.scanned,
                }),
            ),
            Err(e) => failed(e),
        }
    }
}

fn failed(e: String) -> Reply {
    error!("logs: {e}");
    (502, json!({"error": e}))
}

fn layout_now() -> i64 {
    Record::now_ns()
}

fn constant_time_eq(a: &[u8], b: &[u8]) -> bool {
    a.len() == b.len() && a.iter().zip(b).fold(0u8, |acc, (x, y)| acc | (x ^ y)) == 0
}

/// `{time_ns}.{ulid}`: where the next page starts.
pub fn cursor(time_ns: i64, id: u128) -> String {
    format!("{time_ns}.{}", layout::ulid(id))
}

fn parse_cursor(s: &str) -> Option<(i64, u128)> {
    let (t, id) = s.split_once('.')?;
    Some((t.parse().ok()?, layout::parse_ulid(id)?))
}

/// `503`, `5xx` or `500-599`, as an inclusive range.
fn parse_status(s: &str) -> Option<(u16, u16)> {
    let s = s.trim().to_ascii_lowercase();
    if let Some(class) = s.strip_suffix("xx") {
        let c: u16 = class.parse().ok().filter(|c| (1..=5).contains(c))?;
        return Some((c * 100, c * 100 + 99));
    }
    if let Some((lo, hi)) = s.split_once('-') {
        let (lo, hi) = (lo.parse().ok()?, hi.parse().ok()?);
        return (lo <= hi).then_some((lo, hi));
    }
    let v = s.parse().ok()?;
    Some((v, v))
}

/// A query from the request's query string.
pub fn parse_query(
    qs: &str,
    environment: &str,
    now_ns: i64,
    max_range: Duration,
) -> Result<Query, String> {
    let mut q = Query {
        environment: environment.to_string(),
        limit: DEFAULT_LIMIT,
        ..Default::default()
    };
    let (mut from, mut to) = (None, None);
    let text = |v: &str| (!v.is_empty()).then(|| v.to_string());
    for (k, v) in url::form_urlencoded::parse(qs.as_bytes()) {
        let v = v.trim();
        match k.as_ref() {
            "environment" | "env" => {
                if v.is_empty() || v.contains(['/', '.']) {
                    return Err(format!("bad environment {v:?}"));
                }
                q.environment = v.to_string();
            }
            "from" => from = Some(parse_time(v).ok_or(format!("bad from {v:?}"))?),
            "to" => to = Some(parse_time(v).ok_or(format!("bad to {v:?}"))?),
            "route_id" => q.route_id = text(v),
            "service_id" => q.service_id = text(v),
            "consumer" => q.consumer = text(v),
            "client_ip" => q.client_ip = text(v),
            "trace_id" => {
                let t = v.to_ascii_lowercase();
                if crate::logstore::record::hex_bytes::<16>(&t).is_none() {
                    return Err(format!("bad trace_id {v:?}: 32 hex digits"));
                }
                q.trace_id = Some(t);
            }
            "method" => q.method = text(&v.to_ascii_uppercase()),
            "host" => q.host = text(&v.to_ascii_lowercase()),
            "kind" => q.kind = text(v),
            "status" => q.status = Some(parse_status(v).ok_or(format!("bad status {v:?}"))?),
            "min_latency_ms" => {
                q.min_latency_ms = Some(v.parse().map_err(|_| format!("bad min_latency_ms {v:?}"))?)
            }
            "q" => q.text = text(v),
            "limit" => {
                let n: usize = v.parse().map_err(|_| format!("bad limit {v:?}"))?;
                q.limit = n.clamp(1, MAX_LIMIT);
            }
            "cursor" => q.before = Some(parse_cursor(v).ok_or(format!("bad cursor {v:?}"))?),
            other => return Err(format!("unknown parameter {other:?}")),
        }
    }
    let to = to.unwrap_or(now_ns + 1);
    let from = from.unwrap_or(to - HOUR_NS);
    if from >= to {
        return Err("from must be before to".into());
    }
    if (to - from) as u128 > max_range.as_nanos() {
        return Err(format!(
            "the range is wider than {} hours",
            max_range.as_secs() / 3600
        ));
    }
    q.from_ns = from;
    q.to_ns = to;
    Ok(q)
}

/// A record as the API shows it.
pub fn to_json(r: &Record) -> Value {
    json!({
        "id": layout::ulid(r.id),
        "time": layout::rfc3339(r.time_ns),
        "kind": r.kind,
        "route_id": r.route_id,
        "service_id": r.service_id,
        "consumer": r.consumer,
        "method": r.method,
        "host": r.host,
        "uri": r.uri,
        "status": r.status,
        "client_ip": r.client_ip,
        "protocol": r.protocol,
        "upstream_addr": r.upstream_addr,
        "upstream_status": r.upstream_status,
        "latency_ms": r.latency_ms,
        "upstream_latency_ms": r.upstream_latency_ms,
        "request_bytes": r.request_bytes,
        "response_bytes": r.response_bytes,
        "user_agent": r.user_agent,
        "trace_id": r.trace_id,
        "span_id": r.span_id,
    })
}

#[async_trait::async_trait]
impl pingora::apps::http_app::ServeHttp for Api {
    async fn response(
        &self,
        session: &mut pingora::protocols::http::ServerSession,
    ) -> http::Response<Vec<u8>> {
        let req = session.req_header();
        let auth = req
            .headers
            .get("authorization")
            .and_then(|v| v.to_str().ok())
            .map(str::to_string);
        let (method, path, query) = (
            req.method.as_str().to_string(),
            req.uri.path().to_string(),
            req.uri.query().map(str::to_string),
        );
        let (status, body) = self
            .handle(&method, &path, query.as_deref(), auth.as_deref())
            .await;
        let body = serde_json::to_vec(&body).unwrap_or_default();
        http::Response::builder()
            .status(status)
            .header("content-type", "application/json")
            .header("content-length", body.len())
            .header("cache-control", "no-store")
            .body(body)
            .unwrap_or_default()
    }
}

/// Compacts the bucket every `interval`, until the server stops.
pub struct Compactor {
    pub bucket: Bucket,
    pub config: CompactConfig,
    pub interval: Duration,
}

#[async_trait::async_trait]
impl pingora::services::background::BackgroundService for Compactor {
    async fn start(&self, mut shutdown: pingora::server::ShutdownWatch) {
        info!(
            "logs: compacting {} every {}s",
            self.bucket.url,
            self.interval.as_secs()
        );
        loop {
            let m = metrics();
            match compact::pass(&self.bucket, &self.config, Record::now_ns()).await {
                Ok(r) => {
                    m.logstore_compactions.with_label_values(&["ok"]).inc();
                    m.logstore_compacted_files.inc_by(r.inputs as u64);
                    m.logstore_deleted_files.inc_by(r.deleted as u64);
                    if r.compacted > 0 || r.deleted > 0 {
                        info!(
                            "logs: compacted {} hours ({} files into {}, {} records), deleted {} files",
                            r.compacted, r.inputs, r.outputs, r.records, r.deleted
                        );
                    }
                }
                Err(e) => {
                    m.logstore_compactions.with_label_values(&["error"]).inc();
                    error!("logs: compaction: {e}");
                }
            }
            tokio::select! {
                _ = tokio::time::sleep(self.interval) => {}
                _ = shutdown.changed() => return,
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::logstore::query::tests::{rec, store};

    const T0: i64 = 1_797_933_600 * 1_000_000_000; // 2026-12-22T10:00:00Z
    const DAY: Duration = Duration::from_secs(86_400);

    #[test]
    fn query_strings() {
        let q = parse_query("", "prod", T0, DAY).unwrap();
        assert_eq!(
            (q.environment.as_str(), q.from_ns, q.to_ns),
            ("prod", T0 + 1 - HOUR_NS, T0 + 1)
        );
        assert_eq!(q.limit, DEFAULT_LIMIT);
        let q = parse_query(
            "env=stage&from=2026-12-22T09:00:00Z&to=2026-12-22T10:00:00Z&route_id=r1\
             &status=5xx&method=get&host=API.test&q=%2Fitems&limit=5000\
             &trace_id=4BF92F3577B34DA6A3CE929D0E0E4736&min_latency_ms=2.5",
            "prod",
            T0,
            DAY,
        )
        .unwrap();
        assert_eq!(q.environment, "stage");
        assert_eq!((q.from_ns, q.to_ns), (T0 - HOUR_NS, T0));
        assert_eq!(q.status, Some((500, 599)));
        assert_eq!(q.method.as_deref(), Some("GET"));
        assert_eq!(q.host.as_deref(), Some("api.test"));
        assert_eq!(q.text.as_deref(), Some("/items"));
        assert_eq!(q.limit, MAX_LIMIT);
        assert_eq!(
            q.trace_id.as_deref(),
            Some("4bf92f3577b34da6a3ce929d0e0e4736")
        );
        assert_eq!(q.min_latency_ms, Some(2.5));
        assert_eq!(
            parse_query("status=404", "p", T0, DAY).unwrap().status,
            Some((404, 404))
        );
        assert_eq!(
            parse_query("status=400-403", "p", T0, DAY).unwrap().status,
            Some((400, 403))
        );
        let c = cursor(T0, 77);
        assert_eq!(
            parse_query(&format!("cursor={c}"), "p", T0, DAY)
                .unwrap()
                .before,
            Some((T0, 77))
        );
        for bad in [
            "status=6xx",
            "status=x",
            "from=yesterday",
            "from=2026-12-22T11:00:00Z&to=2026-12-22T10:00:00Z",
            "from=2026-12-01",
            "trace_id=abc",
            "cursor=nope",
            "env=../x",
            "limit=-1",
            "colour=blue",
        ] {
            assert!(parse_query(bad, "p", T0, DAY).is_err(), "{bad}");
        }
    }

    #[tokio::test]
    async fn the_api_pages_through_the_bucket() {
        let tmp = tempfile::tempdir().unwrap();
        let recs: Vec<Record> = (0..30)
            .map(|i| rec(i, T0 + i64::from(i) * 1_000_000_000))
            .collect();
        let api = Api {
            bucket: store(tmp.path(), &recs, 10).await,
            token: Some("s3cret".into()),
            environment: "prod".into(),
            max_range: Duration::from_secs(400 * 86_400),
        };
        let range = "from=2026-12-22T09:00:00Z&to=2026-12-22T12:00:00Z";
        assert_eq!(api.handle("GET", "/healthz", None, None).await.0, 200);
        let (status, _) = api.handle("GET", "/v1/logs", Some(range), None).await;
        assert_eq!(status, 401);
        let (status, _) = api
            .handle("GET", "/v1/logs", Some(range), Some("Bearer nope"))
            .await;
        assert_eq!(status, 401);
        let auth = Some("Bearer s3cret");
        assert_eq!(api.handle("POST", "/v1/logs", None, auth).await.0, 405);
        assert_eq!(api.handle("GET", "/v2", None, auth).await.0, 404);
        assert_eq!(
            api.handle("GET", "/v1/logs", Some("status=9xx"), auth)
                .await
                .0,
            400
        );

        let (status, body) = api
            .handle("GET", "/v1/logs", Some(&format!("{range}&limit=20")), auth)
            .await;
        assert_eq!(status, 200, "{body}");
        let page = body["records"].as_array().unwrap();
        assert_eq!(page.len(), 20);
        assert_eq!(page[0]["id"], layout::ulid(recs[29].id));
        assert_eq!(page[0]["time"], "2026-12-22T10:00:29.000Z");
        assert_eq!(page[0]["status"], 503);
        assert_eq!(body["scanned"]["files"], 3);
        let next = body["next_cursor"].as_str().unwrap().to_string();
        let (_, body) = api
            .handle(
                "GET",
                "/v1/logs",
                Some(&format!("{range}&limit=20&cursor={next}")),
                auth,
            )
            .await;
        let rest = body["records"].as_array().unwrap();
        assert_eq!(rest.len(), 10);
        assert_eq!(rest[9]["id"], layout::ulid(recs[0].id));
        assert!(body["next_cursor"].is_null());

        let (_, body) = api.handle("GET", "/v1/environments", None, auth).await;
        assert_eq!(body["environments"], json!(["prod"]));
    }
}
