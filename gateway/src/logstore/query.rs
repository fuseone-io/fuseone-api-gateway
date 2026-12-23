// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Searching the bucket: newest first, a page at a time.
//!
//! A query names an environment and a time range. Only the hours of the
//! range are listed; in each, the files to read come from the compactor's
//! manifest ([`crate::logstore::manifest`]). In a file, a row group is
//! skipped when its statistics put its times or statuses outside the query,
//! or when a bloom filter says the trace, route, consumer or client looked
//! for is not in it. What is read is filtered row by row. An hour is read
//! whole (files overlap in time), so a page ends at an hour's end: the
//! cursor carries the last record's time and id.

use std::sync::Arc;

use futures::{StreamExt, TryStreamExt};
use object_store::{ObjectMeta, ObjectStore};
use parquet::arrow::async_reader::ParquetRecordBatchStreamBuilder;
use parquet::file::statistics::Statistics;

use crate::logstore::bucket::Bucket;
use crate::logstore::layout::{self, HOUR_NS};
use crate::logstore::manifest;
use crate::logstore::parquet::records;
use crate::logstore::record::{hex_bytes, Record};

/// Files read at once.
const PARALLEL_FILES: usize = 8;

#[derive(Debug, Clone, Default, PartialEq)]
pub struct Query {
    pub environment: String,
    /// `[from, to)`, Unix nanoseconds.
    pub from_ns: i64,
    pub to_ns: i64,
    pub route_id: Option<String>,
    pub service_id: Option<String>,
    pub consumer: Option<String>,
    pub client_ip: Option<String>,
    /// Lowercase hex.
    pub trace_id: Option<String>,
    pub method: Option<String>,
    pub host: Option<String>,
    pub kind: Option<String>,
    /// Inclusive range: `500` is `500..=500`, `5xx` is `500..=599`.
    pub status: Option<(u16, u16)>,
    pub min_latency_ms: Option<f64>,
    /// Case-insensitive text in the URI, host, user agent, upstream,
    /// route, consumer or client address.
    pub text: Option<String>,
    /// WAF verdict: `pass`, `detected`, `blocked`, or `events` (either of
    /// the last two).
    pub waf: Option<String>,
    pub waf_profile: Option<String>,
    /// A rule the WAF matched.
    pub waf_rule: Option<i32>,
    pub limit: usize,
    /// Records strictly older than this (time, id): the previous page's end.
    pub before: Option<(i64, u128)>,
}

/// What a page cost.
#[derive(Debug, Clone, Default, PartialEq, serde::Serialize)]
pub struct Scanned {
    pub hours: usize,
    pub files: usize,
    pub row_groups: usize,
    pub row_groups_skipped: usize,
    pub rows: usize,
}

#[derive(Debug, Default)]
pub struct Page {
    pub records: Vec<Record>,
    /// Where the next page starts, when there may be one.
    pub next: Option<(i64, u128)>,
    pub scanned: Scanned,
}

impl Query {
    /// Whether a record answers the query.
    pub fn matches(&self, r: &Record) -> bool {
        let eq = |want: &Option<String>, got: Option<&str>| {
            want.as_deref().is_none_or(|w| Some(w) == got)
        };
        r.time_ns >= self.from_ns
            && r.time_ns < self.to_ns
            && self.before.is_none_or(|b| (r.time_ns, r.id) < b)
            && eq(&self.route_id, r.route_id.as_deref())
            && eq(&self.service_id, r.service_id.as_deref())
            && eq(&self.consumer, r.consumer.as_deref())
            && eq(&self.client_ip, Some(&r.client_ip))
            && eq(&self.trace_id, r.trace_id.as_deref())
            && eq(&self.method, r.method.as_deref())
            && eq(&self.host, r.host.as_deref())
            && eq(&self.kind, Some(&r.kind))
            && self
                .status
                .is_none_or(|(lo, hi)| (lo..=hi).contains(&r.status))
            && self.min_latency_ms.is_none_or(|m| r.latency_ms >= m)
            && self.text.as_deref().is_none_or(|t| text_matches(r, t))
            && self
                .waf
                .as_deref()
                .is_none_or(|w| match r.waf_verdict.as_deref() {
                    Some(v) if w == "events" => v == "detected" || v == "blocked",
                    v => v == Some(w),
                })
            && eq(&self.waf_profile, r.waf_profile.as_deref())
            && self.waf_rule.is_none_or(|id| {
                r.waf_rules
                    .as_deref()
                    .is_some_and(|rules| rules.contains(&format!("\"id\":{id},")))
            })
    }

    /// Whether only requests the WAF inspected match.
    fn needs_waf(&self) -> bool {
        self.waf.is_some() || self.waf_profile.is_some() || self.waf_rule.is_some()
    }

    /// Whether only requests where the WAF matched rules can match (a
    /// block by a rule that logs nothing has none: verdicts are looked up
    /// by `waf_verdict`).
    fn needs_waf_rules(&self) -> bool {
        self.waf_rule.is_some()
    }

    /// Whether a row group whose verdicts lie between `lo` and `hi` may hold
    /// the verdict asked for.
    fn verdicts_may_match(&self, lo: &[u8], hi: &[u8]) -> bool {
        let wanted: &[&[u8]] = match self.waf.as_deref() {
            Some("events") => &[b"blocked", b"detected"],
            Some(w) => &[w.as_bytes()],
            None => return true,
        };
        wanted.iter().any(|w| lo <= *w && *w <= hi)
    }

    /// Values a row group must hold, by bloom-filtered column.
    fn blooms(&self) -> Vec<(&'static str, Vec<u8>)> {
        let mut out = vec![];
        for (col, v) in [
            ("route_id", &self.route_id),
            ("consumer", &self.consumer),
            ("client_ip", &self.client_ip),
        ] {
            if let Some(v) = v {
                out.push((col, v.as_bytes().to_vec()));
            }
        }
        if let Some(t) = self.trace_id.as_deref().and_then(hex_bytes::<16>) {
            out.push(("trace_id", t.to_vec()));
        }
        out
    }
}

fn text_matches(r: &Record, t: &str) -> bool {
    let t = t.to_lowercase();
    [
        r.uri.as_deref(),
        r.host.as_deref(),
        r.user_agent.as_deref(),
        r.upstream_addr.as_deref(),
        r.route_id.as_deref(),
        r.consumer.as_deref(),
        Some(r.client_ip.as_str()),
    ]
    .into_iter()
    .flatten()
    .any(|f| f.to_lowercase().contains(&t))
}

/// Runs a query.
pub async fn run(bucket: &Bucket, q: &Query) -> Result<Page, String> {
    let limit = q.limit.max(1);
    let to = match q.before {
        Some((t, _)) => q.to_ns.min(t.saturating_add(1)),
        None => q.to_ns,
    };
    let mut page = Page::default();
    if to <= q.from_ns {
        return Ok(page);
    }
    let first = q.from_ns.div_euclid(HOUR_NS);
    let mut hour = (to - 1).div_euclid(HOUR_NS);
    while hour >= first {
        let dir = layout::hour(&bucket.prefix, &q.environment, hour);
        let (m, files) = manifest::hour(bucket.store.as_ref(), &dir).await?;
        let live: Vec<ObjectMeta> = m.live(&files).into_iter().cloned().collect();
        page.scanned.hours += 1;
        let read: Vec<(Vec<Record>, Scanned)> = futures::stream::iter(live)
            .map(|f| read_file(bucket.store.clone(), f, q))
            .buffer_unordered(PARALLEL_FILES)
            .try_collect()
            .await?;
        let mut found = vec![];
        for (recs, s) in read {
            page.scanned.files += 1;
            page.scanned.row_groups += s.row_groups;
            page.scanned.row_groups_skipped += s.row_groups_skipped;
            page.scanned.rows += s.rows;
            found.extend(recs);
        }
        found.sort_by_key(|r| std::cmp::Reverse((r.time_ns, r.id)));
        found.dedup_by_key(|r| r.id);
        page.records.extend(found);
        if page.records.len() >= limit {
            page.records.truncate(limit);
            page.next = page.records.last().map(|r| (r.time_ns, r.id));
            break;
        }
        hour -= 1;
    }
    Ok(page)
}

/// The records of a file that answer the query.
async fn read_file(
    store: Arc<dyn ObjectStore>,
    file: ObjectMeta,
    q: &Query,
) -> Result<(Vec<Record>, Scanned), String> {
    let fail = |e: &dyn std::fmt::Display| format!("{}: {e}", file.location);
    let reader = crate::logstore::io::Reader::new(store, &file);
    let mut builder = ParquetRecordBatchStreamBuilder::new(reader)
        .await
        .map_err(|e| fail(&e))?;
    let meta = builder.metadata().clone();
    let columns = meta.file_metadata().schema_descr().columns().to_vec();
    let index = |name: &str| columns.iter().position(|c| c.name() == name);
    let (time, status) = (index("timestamp"), index("status"));
    let verdict = index("waf_verdict").filter(|_| q.waf.is_some());
    // a column all null in a row group: no verdict there (or no matches)
    let waf_column = if q.needs_waf_rules() {
        index("waf_rules")
    } else if q.needs_waf() {
        index("waf_verdict")
    } else {
        None
    };
    // files from before the WAF columns hold no verdict
    if q.needs_waf() && index("waf_verdict").is_none() {
        let groups = meta.num_row_groups();
        return Ok((
            vec![],
            Scanned {
                row_groups: groups,
                row_groups_skipped: groups,
                ..Default::default()
            },
        ));
    }
    let blooms: Vec<(usize, Vec<u8>)> = q
        .blooms()
        .into_iter()
        .filter_map(|(c, v)| index(c).map(|i| (i, v)))
        .collect();
    let mut scanned = Scanned::default();
    let mut groups = vec![];
    'groups: for (i, rg) in meta.row_groups().iter().enumerate() {
        scanned.row_groups += 1;
        if let Some(Statistics::Int64(s)) = time.and_then(|c| rg.column(c).statistics()) {
            if let (Some(&lo), Some(&hi)) = (s.min_opt(), s.max_opt()) {
                if hi < q.from_ns || lo >= q.to_ns || q.before.is_some_and(|(t, _)| lo > t) {
                    scanned.row_groups_skipped += 1;
                    continue;
                }
            }
        }
        if let (Some((want_lo, want_hi)), Some(Statistics::Int32(s))) =
            (q.status, status.and_then(|c| rg.column(c).statistics()))
        {
            if let (Some(&lo), Some(&hi)) = (s.min_opt(), s.max_opt()) {
                if hi < i32::from(want_lo) || lo > i32::from(want_hi) {
                    scanned.row_groups_skipped += 1;
                    continue;
                }
            }
        }
        if let Some(c) = waf_column {
            let col = rg.column(c);
            let empty = col
                .statistics()
                .and_then(|s| s.null_count_opt())
                .is_some_and(|n| n == rg.num_rows() as u64);
            if empty {
                scanned.row_groups_skipped += 1;
                continue;
            }
        }
        if let Some(Statistics::ByteArray(s)) = verdict.and_then(|c| rg.column(c).statistics()) {
            if let (Some(lo), Some(hi)) = (s.min_opt(), s.max_opt()) {
                if !q.verdicts_may_match(lo.data(), hi.data()) {
                    scanned.row_groups_skipped += 1;
                    continue;
                }
            }
        }
        for (c, v) in &blooms {
            if let Some(sbbf) = builder
                .get_row_group_column_bloom_filter(i, *c)
                .await
                .map_err(|e| fail(&e))?
            {
                if !sbbf.check(v.as_slice()) {
                    scanned.row_groups_skipped += 1;
                    continue 'groups;
                }
            }
        }
        groups.push(i);
    }
    let mut out = vec![];
    if groups.is_empty() {
        return Ok((out, scanned));
    }
    let mut stream = builder
        .with_row_groups(groups)
        .with_batch_size(8192)
        .build()
        .map_err(|e| fail(&e))?;
    while let Some(batch) = stream.next().await {
        let batch = batch.map_err(|e| fail(&e))?;
        scanned.rows += batch.num_rows();
        out.extend(records(&batch)?.into_iter().filter(|r| q.matches(r)));
    }
    Ok((out, scanned))
}

#[cfg(test)]
pub(crate) mod tests {
    use super::*;
    use crate::logstore::bucket;
    use crate::logstore::writer::{Config, Writer};
    use object_store::ObjectStoreExt;

    // 2026-12-22T10:00:00Z
    const T0: i64 = 1_797_933_600 * 1_000_000_000;
    const MIN: i64 = 60_000_000_000;

    pub(crate) fn rec(i: u32, ns: i64) -> Record {
        Record {
            time_ns: ns,
            id: ((ns as u128) << 16) | i as u128,
            kind: "http".into(),
            route_id: Some(format!("r{}", i % 3)),
            consumer: i.is_multiple_of(2).then(|| "alice".into()),
            method: Some("GET".into()),
            host: Some("api.test".into()),
            uri: Some(format!("/items/{i}?q=Find-Me-{i}")),
            status: [200, 404, 503][i as usize % 3],
            client_ip: format!("10.0.0.{}", i % 5),
            protocol: "HTTP/1.1".into(),
            latency_ms: f64::from(i),
            trace_id: Some(format!("{:032x}", i + 1)),
            ..Default::default()
        }
    }

    /// Records written by a log store writer, flushed every `per_flush`.
    pub(crate) async fn store(dir: &std::path::Path, recs: &[Record], per_flush: usize) -> Bucket {
        let b = bucket::open(dir.join("bucket").to_str().unwrap()).unwrap();
        let mut c = Config::new(dir.join("wal"));
        c.environment = "prod".into();
        let mut w = Writer::open(c, b.clone()).unwrap();
        for chunk in recs.chunks(per_flush) {
            for r in chunk {
                w.push(r).unwrap();
            }
            w.flush().await.unwrap();
        }
        b
    }

    fn query() -> Query {
        Query {
            environment: "prod".into(),
            from_ns: T0 - 24 * HOUR_NS,
            to_ns: T0 + 24 * HOUR_NS,
            limit: 1000,
            ..Default::default()
        }
    }

    // Records each minute for three hours, from 09:00.
    fn three_hours() -> Vec<Record> {
        (0..180)
            .map(|i| rec(i, T0 - HOUR_NS + i64::from(i) * MIN))
            .collect()
    }

    #[tokio::test]
    async fn newest_first_across_hours_and_files() {
        let tmp = tempfile::tempdir().unwrap();
        let recs = three_hours();
        let b = store(tmp.path(), &recs, 25).await;
        let page = run(&b, &query()).await.unwrap();
        assert_eq!(page.records.len(), 180);
        assert_eq!(page.records[0], recs[179]);
        assert_eq!(page.records[179], recs[0]);
        assert_eq!(page.next, None);
        assert_eq!(page.scanned.hours, 48);
        assert!(page.scanned.files >= 3, "{:?}", page.scanned);
    }

    #[tokio::test]
    async fn filters() {
        let tmp = tempfile::tempdir().unwrap();
        let recs = three_hours();
        let b = store(tmp.path(), &recs, 60).await;
        let b = &b;
        let ids = |q: Query| async move {
            let p = run(b, &q).await.unwrap();
            let mut v: Vec<u32> = p.records.iter().map(|r| (r.id & 0xffff) as u32).collect();
            v.sort();
            v
        };
        let all: Vec<u32> = (0..180).collect();
        let want = |f: &dyn Fn(&Record) -> bool| -> Vec<u32> {
            all.iter()
                .copied()
                .filter(|&i| f(&recs[i as usize]))
                .collect()
        };
        let mut q = query();
        q.route_id = Some("r1".into());
        assert_eq!(ids(q).await, want(&|r| r.route_id.as_deref() == Some("r1")));
        let mut q = query();
        q.status = Some((500, 599));
        assert_eq!(ids(q).await, want(&|r| r.status == 503));
        let mut q = query();
        q.consumer = Some("alice".into());
        q.status = Some((404, 404));
        assert_eq!(
            ids(q).await,
            want(&|r| r.consumer.is_some() && r.status == 404)
        );
        let mut q = query();
        q.trace_id = Some(format!("{:032x}", 43));
        assert_eq!(ids(q).await, vec![42]);
        let mut q = query();
        q.text = Some("find-me-17?".into());
        assert_eq!(ids(q).await, Vec::<u32>::new());
        let mut q = query();
        q.text = Some("FIND-ME-17".into());
        assert_eq!(
            ids(q).await,
            want(&|r| r.uri.as_deref().unwrap().contains("Find-Me-17"))
        );
        let mut q = query();
        q.from_ns = T0;
        q.to_ns = T0 + 30 * MIN;
        assert_eq!(ids(q).await, (60..90).collect::<Vec<_>>());
        let mut q = query();
        q.min_latency_ms = Some(170.0);
        q.client_ip = Some("10.0.0.2".into());
        assert_eq!(ids(q).await, vec![172, 177]);
    }

    #[tokio::test]
    async fn pages_follow_their_cursor() {
        let tmp = tempfile::tempdir().unwrap();
        let recs = three_hours();
        let b = store(tmp.path(), &recs, 30).await;
        let mut q = query();
        q.limit = 50;
        let mut seen = vec![];
        loop {
            let p = run(&b, &q).await.unwrap();
            seen.extend(p.records.iter().map(|r| r.id));
            match p.next {
                Some(n) => q.before = Some(n),
                None => break,
            }
        }
        let mut want: Vec<u128> = recs.iter().map(|r| r.id).collect();
        want.reverse();
        assert_eq!(seen, want);
    }

    #[tokio::test]
    async fn blooms_and_statistics_skip_row_groups() {
        let tmp = tempfile::tempdir().unwrap();
        // One file per hour, each holding a single route.
        let recs: Vec<Record> = (0..3)
            .flat_map(|h| {
                (0..10).map(move |i| Record {
                    route_id: Some(format!("only-{h}")),
                    status: 200 + h as u16,
                    ..rec(i, T0 + h * HOUR_NS + i64::from(i) * MIN)
                })
            })
            .collect();
        let b = store(tmp.path(), &recs, 30).await;
        let mut q = query();
        q.route_id = Some("only-1".into());
        let p = run(&b, &q).await.unwrap();
        assert_eq!(p.records.len(), 10);
        assert_eq!(p.scanned.row_groups, 3);
        assert_eq!(p.scanned.row_groups_skipped, 2, "{:?}", p.scanned);
        assert_eq!(p.scanned.rows, 10);
        let mut q = query();
        q.status = Some((202, 299));
        let p = run(&b, &q).await.unwrap();
        assert_eq!((p.records.len(), p.scanned.row_groups_skipped), (10, 2));
        let mut q = query();
        q.trace_id = Some("ffffffffffffffffffffffffffffffff".into());
        let p = run(&b, &q).await.unwrap();
        assert_eq!((p.records.len(), p.scanned.rows), (0, 0));
    }

    /// A WAF verdict every 10th record: blocked by rule 942100 on even
    /// tens, detected (rule 941100) on odd ones; the others passed.
    fn with_waf(r: Record, i: u32) -> Record {
        let (verdict, rules) = match i % 20 {
            0 => ("blocked", Some(r#"[{"id":942100,"msg":"SQL injection"}]"#)),
            10 => ("detected", Some(r#"[{"id":941100,"msg":"XSS"}]"#)),
            _ => ("pass", None),
        };
        Record {
            waf_profile: Some(if i < 90 { "public" } else { "watch" }.into()),
            waf_verdict: Some(verdict.into()),
            waf_rules: rules.map(str::to_string),
            ..r
        }
    }

    #[tokio::test]
    async fn waf_events() {
        let tmp = tempfile::tempdir().unwrap();
        let recs: Vec<Record> = three_hours()
            .into_iter()
            .zip(0..)
            .map(|(r, i)| with_waf(r, i))
            .collect();
        let b = store(tmp.path(), &recs, 60).await;
        let b = &b;
        let ids = |q: Query| async move {
            let p = run(b, &q).await.unwrap();
            let mut v: Vec<u32> = p.records.iter().map(|r| (r.id & 0xffff) as u32).collect();
            v.sort();
            v
        };
        let mut q = query();
        q.waf = Some("events".into());
        assert_eq!(ids(q).await, (0..18).map(|i| i * 10).collect::<Vec<_>>());
        let mut q = query();
        q.waf = Some("blocked".into());
        q.waf_profile = Some("watch".into());
        assert_eq!(ids(q).await, vec![100, 120, 140, 160]);
        let mut q = query();
        q.waf_rule = Some(941100);
        assert_eq!(ids(q).await, vec![10, 30, 50, 70, 90, 110, 130, 150, 170]);
        let mut q = query();
        q.waf_rule = Some(94110);
        assert_eq!(ids(q).await, Vec::<u32>::new(), "a whole id");
    }

    #[tokio::test]
    async fn row_groups_without_waf_events_are_skipped() {
        let tmp = tempfile::tempdir().unwrap();
        // the middle hour alone has an event
        let recs: Vec<Record> = three_hours()
            .into_iter()
            .zip(0u32..)
            .map(|(r, i)| if i == 75 { with_waf(r, 0) } else { r })
            .collect();
        let b = store(tmp.path(), &recs, 60).await;
        let mut q = query();
        q.waf = Some("events".into());
        let p = run(&b, &q).await.unwrap();
        assert_eq!(p.records.len(), 1);
        assert_eq!(
            p.scanned.row_groups_skipped,
            p.scanned.row_groups - 1,
            "{:?}",
            p.scanned
        );
    }

    // A request blocked by a rule that logs nothing has a verdict and no
    // rules: the verdict filters find it, and groups where every request
    // passed are still skipped.
    #[tokio::test]
    async fn a_block_without_messages_is_an_event() {
        let tmp = tempfile::tempdir().unwrap();
        let recs: Vec<Record> = three_hours()
            .into_iter()
            .zip(0u32..)
            .map(|(r, i)| Record {
                waf_profile: Some("p".into()),
                waf_verdict: Some(if i == 75 { "blocked" } else { "pass" }.into()),
                waf_rules: None,
                ..r
            })
            .collect();
        let b = store(tmp.path(), &recs, 60).await;
        for verdict in ["blocked", "events"] {
            let mut q = query();
            q.waf = Some(verdict.into());
            let p = run(&b, &q).await.unwrap();
            assert_eq!(p.records.len(), 1, "{verdict}");
            assert_eq!(
                p.scanned.row_groups_skipped,
                p.scanned.row_groups - 1,
                "{verdict}: {:?}",
                p.scanned
            );
        }
        let mut q = query();
        q.waf = Some("detected".into());
        assert!(run(&b, &q).await.unwrap().records.is_empty());
    }

    #[tokio::test]
    async fn a_record_uploaded_twice_is_returned_once() {
        let tmp = tempfile::tempdir().unwrap();
        let recs = three_hours();
        let b = store(tmp.path(), &recs[..5], 5).await;
        // The same records in another file, as after a crash.
        let bytes = crate::logstore::parquet::encode(&recs[..5], vec![]).unwrap();
        let path = layout::hour(&b.prefix, "prod", (T0 - HOUR_NS) / HOUR_NS).join("x-1-1.parquet");
        b.store.put(&path, bytes.into()).await.unwrap();
        let p = run(&b, &query()).await.unwrap();
        assert_eq!(p.records.len(), 5);
    }
}
