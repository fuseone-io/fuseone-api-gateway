// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `clickhouse-logger`: inserts log entries into a ClickHouse table over its
//! HTTP interface (`INSERT ... FORMAT JSONEachRow`), as APISIX 3.21's
//! clickhouse-logger does.

use super::batch::{Backlog, BatchConf, Batcher, Sink, SinkFuture};
use super::logger::Logger;
use super::BatchedLogger;
use crate::plugins::{invalid, parse, BuildError};
use rand::Rng;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::sync::Arc;
use std::time::Duration;

const NAME: &str = "clickhouse-logger";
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
    endpoint_addr: Option<String>,
    endpoint_addrs: Option<Vec<String>>,
    #[serde(default)]
    user: String,
    #[serde(default)]
    password: String,
    #[serde(default)]
    database: String,
    #[schemars(length(min = 1))]
    logtable: String,
    timeout: Option<i64>,
    ssl_verify: Option<bool>,
}

struct ChSink {
    endpoints: Vec<reqwest::Url>,
    user: String,
    password: String,
    database: String,
    logtable: String,
    client: reqwest::Client,
}

impl ChSink {
    /// The INSERT statement: one JSON object per row, space-separated.
    fn body(&self, entries: &[Value], batch_max_size: usize) -> String {
        let rows = if batch_max_size == 1 {
            entries.first().map(Value::to_string).unwrap_or_default()
        } else {
            entries
                .iter()
                .map(Value::to_string)
                .collect::<Vec<_>>()
                .join(" ")
        };
        format!("INSERT INTO {} FORMAT JSONEachRow {rows}", self.logtable)
    }
}

impl Sink for ChSink {
    fn send<'a>(&'a self, entries: &'a [Value], batch_max_size: usize) -> SinkFuture<'a> {
        Box::pin(async move {
            let url = &self.endpoints[rand::thread_rng().gen_range(0..self.endpoints.len())];
            let host = url.host_str().unwrap_or_default();
            let port = url.port_or_known_default().unwrap_or(80);
            let res = self
                .client
                .post(url.clone())
                .header("content-type", "application/json")
                .header("x-clickhouse-user", &self.user)
                .header("x-clickhouse-key", &self.password)
                .header("x-clickhouse-database", &self.database)
                .body(self.body(entries, batch_max_size))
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

pub struct ClickhouseLogger;

/// `table` or `database.table`, each a plain identifier or `quoted`: the
/// name is written into the INSERT statement as it is.
fn table_name(t: &str) -> bool {
    let part = |p: &str| {
        let mut chars = p.chars();
        match chars.next() {
            Some('`') => {
                p.len() > 2 && p.ends_with('`') && !p[1..p.len() - 1].contains(['`', '\\'])
            }
            Some(c) if c.is_ascii_alphabetic() || c == '_' => {
                chars.all(|c| c.is_ascii_alphanumeric() || c == '_')
            }
            _ => false,
        }
    };
    let parts = split_name(t);
    (1..=2).contains(&parts.len()) && parts.iter().all(|p| part(p))
}

/// `t` split at the dots outside backquotes.
fn split_name(t: &str) -> Vec<&str> {
    let mut parts = Vec::new();
    let (mut start, mut quoted) = (0, false);
    for (i, c) in t.char_indices() {
        match c {
            '`' => quoted = !quoted,
            '.' if !quoted => {
                parts.push(&t[start..i]);
                start = i + 1;
            }
            _ => {}
        }
    }
    parts.push(&t[start..]);
    parts
}

impl ClickhouseLogger {
    pub fn from_conf(conf: &Value) -> Result<BatchedLogger, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let addrs = match (c.endpoint_addr, c.endpoint_addrs) {
            (Some(a), None) => vec![a],
            (None, Some(list)) if !list.is_empty() => list,
            _ => return Err(invalid(NAME, "set endpoint_addr or endpoint_addrs")),
        };
        let endpoints = addrs
            .iter()
            .map(|a| {
                reqwest::Url::parse(a)
                    .ok()
                    .filter(|u| matches!(u.scheme(), "http" | "https") && u.host().is_some())
                    .ok_or_else(|| invalid(NAME, format!("endpoint {a:?} is not an http(s) URL")))
            })
            .collect::<Result<_, _>>()?;
        if !table_name(&c.logtable) {
            return Err(invalid(
                NAME,
                "logtable must name a table: table or database.table, each an identifier or `quoted`",
            ));
        }
        let timeout = c.timeout.unwrap_or(3);
        if timeout < 1 {
            return Err(invalid(NAME, "timeout must be at least 1"));
        }
        let client = reqwest::Client::builder()
            .timeout(Duration::from_secs(timeout as u64))
            .redirect(reqwest::redirect::Policy::none())
            .no_proxy()
            .danger_accept_invalid_certs(!c.ssl_verify.unwrap_or(true))
            .build()
            .map_err(|e| invalid(NAME, e))?;
        let sink = ChSink {
            endpoints,
            user: c.user,
            password: c.password,
            database: c.database,
            logtable: c.logtable,
            client,
        };
        Ok(BatchedLogger {
            name: NAME,
            priority: 398,
            logger: Logger::from_conf(NAME, conf)?,
            batcher: Batcher::new(
                BatchConf::from_conf(NAME, "clickhouse logger", conf)?,
                Arc::new(sink),
                &BACKLOG,
            ),
            original: false,
            envelope: None,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::{http_response, http_server};
    use serde_json::json;

    fn sink(addr: &str) -> ChSink {
        ChSink {
            endpoints: vec![reqwest::Url::parse(&format!("http://{addr}/")).unwrap()],
            user: "u".into(),
            password: "p".into(),
            database: "db".into(),
            logtable: "t".into(),
            client: reqwest::Client::new(),
        }
    }

    #[tokio::test]
    async fn inserts_rows_with_the_credentials_in_headers() {
        let (addr, seen) = http_server(|_| http_response(200, &[], ""));
        sink(&addr)
            .send(&[json!({"a": 1}), json!({"b": 2})], 10)
            .await
            .unwrap();
        let raw = seen.lock().unwrap()[0].clone();
        let lower = raw.to_ascii_lowercase();
        assert!(lower.contains("\r\nx-clickhouse-user: u\r\n"));
        assert!(lower.contains("\r\nx-clickhouse-key: p\r\n"));
        assert!(lower.contains("\r\nx-clickhouse-database: db\r\n"));
        assert!(
            raw.ends_with("\r\n\r\nINSERT INTO t FORMAT JSONEachRow {\"a\":1} {\"b\":2}"),
            "{raw}"
        );
    }

    #[tokio::test]
    async fn error_statuses_fail_the_batch() {
        let (addr, _) = http_server(|_| http_response(500, &[], "Code: 60"));
        let err = sink(&addr).send(&[json!(1)], 1).await.unwrap_err();
        assert!(err.starts_with("server returned status code[500]"), "{err}");
    }

    #[test]
    fn configuration() {
        assert!(
            ClickhouseLogger::from_conf(&json!({"endpoint_addr": "http://ch:8123",
            "user": "u", "password": "p", "database": "d", "logtable": "t"}))
            .is_ok()
        );
        for bad in [
            json!({}),
            json!({"endpoint_addr": "ch:8123"}),
            json!({"endpoint_addrs": []}),
            json!({"endpoint_addr": "http://ch", "timeout": 0}),
        ] {
            assert!(ClickhouseLogger::from_conf(&bad).is_err(), "{bad}");
        }
    }

    #[test]
    fn the_table_must_name_one_table() {
        let conf = |t: &str| {
            json!({"endpoint_addr": "http://ch:8123", "user": "u", "password": "p",
                "database": "d", "logtable": t})
        };
        for good in ["logs", "_t1", "db.logs", "`odd name`", "`db`.`t`"] {
            assert!(ClickhouseLogger::from_conf(&conf(good)).is_ok(), "{good}");
        }
        // an empty table writes INSERT INTO FORMAT ..., and the name goes
        // into the statement as written
        for bad in [
            "",
            " ",
            "logs; DROP TABLE x",
            "a b",
            "1abc",
            "db.",
            "`a`b`",
            "a.b.c",
        ] {
            assert!(ClickhouseLogger::from_conf(&conf(bad)).is_err(), "{bad:?}");
        }
        let missing = json!({"endpoint_addr": "http://ch:8123"});
        assert!(ClickhouseLogger::from_conf(&missing).is_err());
    }
}
