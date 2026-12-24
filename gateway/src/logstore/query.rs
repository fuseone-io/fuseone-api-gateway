// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Searching the bucket: newest first, a page at a time.
//!
//! A query names an environment and a time range. Only the hours of the
//! range are listed; in each, the files to read come from the compactor's
//! manifest ([`crate::logstore::manifest`]). In a file, a row group is
//! skipped when its statistics put its times or statuses outside the query,
//! or when a bloom filter says the trace, route, consumer or client looked
//! for is not in it. What is read is filtered row by row, in place, and
//! only the rows that can still be on the page become records: a page
//! costs what it holds, not what the hour holds. Row groups are read newest
//! first, and one older than the records already found is not read (files
//! overlap in time, so an hour is not cut short otherwise).
//!
//! A record is where it sits: its time, its id and a digest of the rest
//! ([`Record::place`]). Copies that are the same (a batch sent again) are
//! one record; copies that differ are each a record, so what a page holds
//! does not hang on which files a filter, a statistic or a bloom filter
//! passed over, on the files' order, or on the compactor having run. The
//! cursor carries the last record's place.

use std::collections::BTreeMap;
use std::sync::atomic::{AtomicI64, Ordering};
use std::sync::Arc;

use futures::{StreamExt, TryStreamExt};
use object_store::{ObjectMeta, ObjectStore};
use parquet::arrow::arrow_reader::ArrowReaderMetadata;
use parquet::arrow::async_reader::ParquetRecordBatchStreamBuilder;
use parquet::file::statistics::Statistics;

use crate::logstore::bucket::Bucket;
use crate::logstore::layout::{self, HOUR_NS};
use crate::logstore::manifest;
use crate::logstore::parquet::{Rows, Text};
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
    /// An http-callout outcome some call of the request had, or `events`:
    /// `rejected`, `failed` or `failed_ignored`.
    pub callout: Option<String>,
    pub limit: usize,
    /// Records strictly before this place (time, id, digest): the previous
    /// page's end.
    pub before: Option<(i64, u128, u64)>,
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
    pub next: Option<(i64, u128, u64)>,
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
            && self.before.is_none_or(|b| r.place() < b)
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
            && self
                .callout
                .as_deref()
                .is_none_or(|c| callout_matches(c, r.callouts.as_deref()))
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
///
/// An hour gives at most the records still missing from the page: each
/// file's rows are looked at in place, and only those that can still be
/// among the newest are made into records. Files are read newest first
/// (by their statistics), a few at a time, then more at once; one that
/// cannot hold a record newer than those already found is not read.
pub async fn run(bucket: &Bucket, q: &Query) -> Result<Page, String> {
    let limit = q.limit.max(1);
    let to = match q.before {
        Some((t, ..)) => q.to_ns.min(t.saturating_add(1)),
        None => q.to_ns,
    };
    let mut page = Page::default();
    if to <= q.from_ns {
        return Ok(page);
    }
    let filter = Filter::new(q);
    let first = q.from_ns.div_euclid(HOUR_NS);
    let mut hour = (to - 1).div_euclid(HOUR_NS);
    while hour >= first {
        let dir = layout::hour(&bucket.prefix, &q.environment, hour);
        let (m, files) = manifest::hour(bucket.store.as_ref(), &dir).await?;
        let live: Vec<ObjectMeta> = m.live(&files).into_iter().cloned().collect();
        page.scanned.hours += 1;
        let need = limit - page.records.len();
        let found = read_hour(bucket.store.clone(), live, &filter, need, &mut page.scanned).await?;
        page.records.extend(found);
        if page.records.len() >= limit {
            page.records.truncate(limit);
            page.next = page.records.last().map(Record::place);
            break;
        }
        hour -= 1;
    }
    Ok(page)
}

/// A query made ready for rows: the text lowered once, the trace as bytes.
struct Filter<'q> {
    q: &'q Query,
    text: Option<String>,
    /// `Some(None)`: a trace no record can have (not 32 lowercase hex).
    trace: Option<Option<[u8; 16]>>,
    /// The WAF rule looked for, as it is written in `waf_rules`.
    waf_rule: Option<String>,
}

impl<'q> Filter<'q> {
    fn new(q: &'q Query) -> Self {
        let lower_hex = |t: &str| t.bytes().all(|c| matches!(c, b'0'..=b'9' | b'a'..=b'f'));
        Filter {
            q,
            text: q.text.as_deref().map(str::to_lowercase),
            waf_rule: q.waf_rule.map(|id| format!("\"id\":{id},")),
            trace: q
                .trace_id
                .as_deref()
                .map(|t| hex_bytes::<16>(t).filter(|_| lower_hex(t))),
        }
    }

    /// As [`Query::matches`] on the row's record, but for the cursor's
    /// digest: a row of the cursor's time and id passes, its record is to
    /// be checked with [`Filter::after_cursor`].
    fn row(&self, r: &Rows, i: usize) -> bool {
        let q = self.q;
        let eq = |want: &Option<String>, got: Option<&str>| {
            want.as_deref().is_none_or(|w| Some(w) == got)
        };
        let (time, id) = r.key(i);
        time >= q.from_ns
            && time < q.to_ns
            && q.before.is_none_or(|(bt, bid, _)| (time, id) <= (bt, bid))
            && eq(&q.route_id, r.text(Text::RouteId, i))
            && eq(&q.service_id, r.text(Text::ServiceId, i))
            && eq(&q.consumer, r.text(Text::Consumer, i))
            && eq(&q.client_ip, Some(r.text(Text::ClientIp, i).unwrap_or("")))
            && match &self.trace {
                None => true,
                Some(want) => want.is_some_and(|w| r.trace_id(i) == Some(&w[..])),
            }
            && eq(&q.method, r.text(Text::Method, i))
            && eq(&q.host, r.text(Text::Host, i))
            && eq(&q.kind, Some(r.text(Text::Kind, i).unwrap_or("")))
            && q.status
                .is_none_or(|(lo, hi)| (lo..=hi).contains(&r.status(i)))
            && q.min_latency_ms.is_none_or(|m| r.latency_ms(i) >= m)
            && self.text.as_deref().is_none_or(|t| {
                [
                    r.text(Text::Uri, i),
                    r.text(Text::Host, i),
                    r.text(Text::UserAgent, i),
                    r.text(Text::UpstreamAddr, i),
                    r.text(Text::RouteId, i),
                    r.text(Text::Consumer, i),
                    Some(r.text(Text::ClientIp, i).unwrap_or("")),
                ]
                .into_iter()
                .flatten()
                .any(|f| contains_lowered(f, t))
            })
            && q.waf
                .as_deref()
                .is_none_or(|w| match r.text(Text::WafVerdict, i) {
                    Some(v) if w == "events" => v == "detected" || v == "blocked",
                    v => v == Some(w),
                })
            && eq(&q.waf_profile, r.text(Text::WafProfile, i))
            && self.waf_rule.as_deref().is_none_or(|needle| {
                r.text(Text::WafRules, i)
                    .is_some_and(|rules| rules.contains(needle))
            })
            && q.callout
                .as_deref()
                .is_none_or(|c| callout_matches(c, r.text(Text::Callouts, i)))
    }
}

/// Whether a request whose http-callout events are `events` (JSON) had a
/// call of outcome `want`, or of any of `rejected`, `failed` and
/// `failed_ignored` for `events`.
fn callout_matches(want: &str, events: Option<&str>) -> bool {
    let Some(events) = events else {
        return false;
    };
    let had = |o: &str| events.contains(&format!("\"event\":\"{o}\""));
    match want {
        "events" => ["rejected", "failed", "failed_ignored"]
            .into_iter()
            .any(had),
        o => had(o),
    }
}

impl Filter<'_> {
    /// Whether a record (of a row that passed) is before the cursor.
    fn after_cursor(&self, r: &Record) -> bool {
        self.q.before.is_none_or(|b| r.place() < b)
    }

    /// Whether rows of this time and id need their record made to be
    /// checked against the cursor.
    fn at_cursor(&self, key: (i64, u128)) -> bool {
        self.q.before.is_some_and(|(t, id, _)| (t, id) == key)
    }
}

/// Whether `field`, lowercased, contains `needle` (already lowercase),
/// without lowering an ASCII field into a new string.
fn contains_lowered(field: &str, needle: &str) -> bool {
    if needle.is_empty() {
        return true;
    }
    if field.is_ascii() {
        // a lowercase ASCII field holds only ASCII
        needle.is_ascii()
            && field
                .as_bytes()
                .windows(needle.len())
                .any(|w| w.eq_ignore_ascii_case(needle.as_bytes()))
    } else {
        field.to_lowercase().contains(needle)
    }
}

type Place = (i64, u128, u64);

/// The newest records found, at most `need`, by place.
struct Top {
    need: usize,
    found: BTreeMap<Place, Record>,
}

impl Top {
    fn new(need: usize) -> Self {
        Top {
            need,
            found: BTreeMap::new(),
        }
    }

    /// Whether a record of this time and id could still be among them
    /// (one of the same time and id as the oldest too: its digest decides).
    fn wants(&self, key: (i64, u128)) -> bool {
        self.found.len() < self.need
            || self
                .found
                .first_key_value()
                .is_some_and(|(k, _)| key >= (k.0, k.1))
    }

    fn add(&mut self, r: Record) {
        let place = r.place();
        if self.found.len() >= self.need
            && self
                .found
                .first_key_value()
                .is_some_and(|(k, _)| place <= *k)
        {
            return;
        }
        self.found.insert(place, r);
        if self.found.len() > self.need {
            self.found.pop_first();
        }
    }

    /// The time no record older than can be among them, once full.
    fn floor(&self) -> Option<i64> {
        (self.found.len() >= self.need)
            .then(|| self.found.first_key_value().map(|(k, _)| k.0))
            .flatten()
    }

    fn merge(&mut self, other: Top) {
        for r in other.found.into_values() {
            self.add(r);
        }
    }

    /// Newest first.
    fn records(self) -> Vec<Record> {
        self.found.into_values().rev().collect()
    }
}

/// Row groups whose file's metadata is kept between finding and reading
/// them, the newest: the others read it again, so an hour of many small
/// files does not hold all of theirs at once.
const METADATA_KEPT: usize = 64;

/// A row group worth reading: its file, and its newest time.
struct Group {
    file: ObjectMeta,
    /// Read again when not kept.
    meta: Option<ArrowReaderMetadata>,
    index: usize,
    newest: i64,
}

/// The newest `need` records of an hour's files.
async fn read_hour(
    store: Arc<dyn ObjectStore>,
    files: Vec<ObjectMeta>,
    filter: &Filter<'_>,
    need: usize,
    scanned: &mut Scanned,
) -> Result<Vec<Record>, String> {
    let mut opened = futures::stream::iter(files)
        .map(|f| groups(store.clone(), f, filter.q))
        .buffer_unordered(PARALLEL_FILES);
    let mut todo: Vec<Group> = vec![];
    // the groups holding metadata, oldest on top
    let mut kept = std::collections::BinaryHeap::new();
    while let Some(found) = opened.next().await {
        let (g, s) = found?;
        scanned.files += 1;
        scanned.row_groups += s.row_groups;
        scanned.row_groups_skipped += s.row_groups_skipped;
        for g in g {
            kept.push(std::cmp::Reverse((g.newest, todo.len())));
            todo.push(g);
            if kept.len() > METADATA_KEPT {
                if let Some(std::cmp::Reverse((_, at))) = kept.pop() {
                    todo[at].meta = None;
                }
            }
        }
    }
    drop(opened);
    todo.sort_by_key(|g| std::cmp::Reverse(g.newest));
    let floor = AtomicI64::new(i64::MIN);
    let mut top = Top::new(need);
    let mut todo = todo.into_iter().peekable();
    let mut wave = 1;
    while todo.peek().is_some() {
        let mut now = vec![];
        while now.len() < wave {
            let Some(g) = todo.next() else { break };
            if g.newest < floor.load(Ordering::Relaxed) {
                // older than the records found: so is every group after it
                scanned.row_groups_skipped += 1 + todo.len();
                todo.by_ref().for_each(drop);
                break;
            }
            now.push(g);
        }
        let read: Vec<(Top, usize)> = futures::stream::iter(now)
            .map(|g| read_group(store.clone(), g, filter, need, &floor))
            .buffer_unordered(PARALLEL_FILES)
            .try_collect()
            .await?;
        for (t, rows) in read {
            scanned.rows += rows;
            top.merge(t);
        }
        if let Some(f) = top.floor() {
            floor.fetch_max(f, Ordering::Relaxed);
        }
        wave = (wave * 2).min(PARALLEL_FILES);
    }
    Ok(top.records())
}

/// A file's row groups that can answer the query, by their statistics and
/// bloom filters.
async fn groups(
    store: Arc<dyn ObjectStore>,
    file: ObjectMeta,
    q: &Query,
) -> Result<(Vec<Group>, Scanned), String> {
    let fail = |e: &dyn std::fmt::Display| format!("{}: {e}", file.location);
    let mut reader = crate::logstore::io::Reader::new(store, &file);
    let meta = ArrowReaderMetadata::load_async(&mut reader, Default::default())
        .await
        .map_err(|e| fail(&e))?;
    let mut builder = ParquetRecordBatchStreamBuilder::new_with_metadata(reader, meta.clone());
    let md = meta.metadata().clone();
    let columns = md.file_metadata().schema_descr().columns().to_vec();
    let index = |name: &str| columns.iter().position(|c| c.name() == name);
    let (time, status) = (index("timestamp"), index("status"));
    let verdict = index("waf_verdict").filter(|_| q.waf.is_some());
    let callouts = index("callouts");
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
        let groups = md.num_row_groups();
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
    let mut out = vec![];
    'groups: for (i, rg) in md.row_groups().iter().enumerate() {
        scanned.row_groups += 1;
        let mut newest = i64::MAX;
        if let Some(Statistics::Int64(s)) = time.and_then(|c| rg.column(c).statistics()) {
            if let (Some(&lo), Some(&hi)) = (s.min_opt(), s.max_opt()) {
                if hi < q.from_ns || lo >= q.to_ns || q.before.is_some_and(|(t, ..)| lo > t) {
                    scanned.row_groups_skipped += 1;
                    continue;
                }
                newest = hi;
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
        // a row group without callout events holds none of an outcome
        let no_callouts = q.callout.is_some()
            && callouts.is_none_or(|c| {
                let col = rg.column(c);
                col.statistics()
                    .and_then(|s| s.null_count_opt())
                    .is_some_and(|n| n == rg.num_rows() as u64)
            });
        if no_callouts {
            scanned.row_groups_skipped += 1;
            continue;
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
        out.push(Group {
            file: file.clone(),
            meta: Some(meta.clone()),
            index: i,
            newest,
        });
    }
    Ok((out, scanned))
}

/// The newest `need` records of a row group, and the rows read. Rows older
/// than `floor` (the time the hour's records found so far reach) are
/// passed over without being looked at.
async fn read_group(
    store: Arc<dyn ObjectStore>,
    g: Group,
    filter: &Filter<'_>,
    need: usize,
    floor: &AtomicI64,
) -> Result<(Top, usize), String> {
    let fail = |e: &dyn std::fmt::Display| format!("{}: {e}", g.file.location);
    let mut reader = crate::logstore::io::Reader::new(store, &g.file);
    let meta = match g.meta {
        Some(m) => m,
        None => ArrowReaderMetadata::load_async(&mut reader, Default::default())
            .await
            .map_err(|e| fail(&e))?,
    };
    let mut stream = ParquetRecordBatchStreamBuilder::new_with_metadata(reader, meta)
        .with_row_groups(vec![g.index])
        .with_batch_size(8192)
        .build()
        .map_err(|e| fail(&e))?;
    let mut top = Top::new(need);
    let mut rows = 0;
    while let Some(batch) = stream.next().await {
        let batch = batch.map_err(|e| fail(&e))?;
        rows += batch.num_rows();
        let view = Rows::new(&batch)?;
        let floor_now = floor.load(Ordering::Relaxed);
        // chosen by time and id first: only the rows still among the
        // newest at the batch's end are made into records (rows come
        // oldest first, so each would otherwise beat the last and be
        // dropped by the next); `need` times and ids hold `need` records
        let mut chosen: BTreeMap<(i64, u128), Vec<usize>> = BTreeMap::new();
        for i in 0..view.len() {
            let key = view.key(i);
            if key.0 < floor_now
                || !top.wants(key)
                || (chosen.len() >= need && chosen.first_key_value().is_some_and(|(k, _)| key < *k))
                || !filter.row(&view, i)
                || (filter.at_cursor(key) && !filter.after_cursor(&view.record(i)))
            {
                continue;
            }
            chosen.entry(key).or_default().push(i);
            if chosen.len() > need {
                chosen.pop_first();
            }
        }
        for i in chosen.into_values().flatten() {
            top.add(view.record(i));
        }
        if let Some(f) = top.floor() {
            floor.fetch_max(f, Ordering::Relaxed);
        }
    }
    Ok((top, rows))
}

#[cfg(test)]
pub(crate) mod tests {
    use super::*;
    use crate::logstore::parquet::records;

    /// The reader as it was before the page cost followed the page: every
    /// record of an hour, sorted, with the rule for copies made explicit
    /// (a record is its place: copies that are the same are one). What
    /// `run` answers must be the same.
    pub(crate) async fn reference_run(bucket: &Bucket, q: &Query) -> Result<Page, String> {
        let limit = q.limit.max(1);
        let to = match q.before {
            Some((t, ..)) => q.to_ns.min(t.saturating_add(1)),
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
                .map(|f| reference_read_file(bucket.store.clone(), f, q))
                .buffered(PARALLEL_FILES)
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
            found.sort_by_key(|r| std::cmp::Reverse(r.place()));
            found.dedup_by_key(|r| r.place());
            page.records.extend(found);
            if page.records.len() >= limit {
                page.records.truncate(limit);
                page.next = page.records.last().map(Record::place);
                break;
            }
            hour -= 1;
        }
        Ok(page)
    }

    /// The records of a file that answer the query.
    async fn reference_read_file(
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
                    if hi < q.from_ns || lo >= q.to_ns || q.before.is_some_and(|(t, ..)| lo > t) {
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

    #[test]
    fn callout_events_are_looked_up_by_outcome() {
        let with = |events: &str| Record {
            time_ns: 10,
            callouts: Some(events.to_string()),
            ..Default::default()
        };
        let q = |c: &str| Query {
            from_ns: 0,
            to_ns: 100,
            callout: Some(c.to_string()),
            ..Default::default()
        };
        let ok = with(r#"[{"event":"ok","url":"http://a"}]"#);
        let denied =
            with(r#"[{"event":"ok","url":"http://a"},{"event":"rejected","url":"http://b"}]"#);
        let swallowed = with(r#"[{"event":"failed_ignored","url":"http://a"}]"#);
        let none = Record {
            time_ns: 10,
            ..Default::default()
        };
        assert!(q("ok").matches(&ok) && q("ok").matches(&denied));
        assert!(!q("rejected").matches(&ok) && q("rejected").matches(&denied));
        assert!(q("failed_ignored").matches(&swallowed) && !q("failed").matches(&swallowed));
        assert!(!q("events").matches(&ok) && q("events").matches(&denied));
        assert!(q("events").matches(&swallowed) && !q("events").matches(&none));
        assert!(!q("ok").matches(&none));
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

    /// Pages, followed cursor by cursor, are what the reader that sorted
    /// every record of an hour gave: same records, same order, same cursors.
    #[tokio::test]
    async fn pages_are_those_of_the_reader_that_read_everything() {
        let tmp = tempfile::tempdir().unwrap();
        let mut seed = 11u64;
        let mut rnd = |m: u64| {
            seed ^= seed << 13;
            seed ^= seed >> 7;
            seed ^= seed << 17;
            seed % m
        };
        // three hours; times on a coarse grid so many are equal
        let mut recs = vec![];
        for i in 0..1600u32 {
            let ns = T0 - HOUR_NS + (rnd(3 * 3600) as i64) * 1_000_000_000;
            let mut r = rec(i, ns);
            r.id = (u128::from(rnd(1 << 20)) << 32) | u128::from(i);
            r.uri = Some(match i % 11 {
                0 => format!("/caf\u{e9}/{i}/\u{c9}t\u{e9}"),
                1 => format!("/kelvin/\u{212a}/{i}"),
                _ => format!("/items/{i}?q=Find-Me-{}", i % 97),
            });
            r.user_agent = (i % 4 == 0).then(|| format!("Agent/{}", i % 13));
            r.upstream_addr = (i % 3 == 0).then(|| format!("10.9.0.{}:80", i % 6));
            r.kind = if i % 17 == 0 {
                "stream".into()
            } else {
                "http".into()
            };
            r.trace_id = (i % 5 != 0).then(|| format!("{:032x}", i % 400 + 1));
            if i % 3 == 0 {
                r.waf_profile = Some(if i % 2 == 0 { "public" } else { "watch" }.into());
                let (verdict, rule) = match i % 9 {
                    0 => ("blocked", Some(942100)),
                    3 => ("detected", Some(941100 + i % 2)),
                    _ => ("pass", None),
                };
                r.waf_verdict = Some(verdict.into());
                r.waf_rules = rule.map(|id| format!(r#"[{{"id":{id},"msg":"m"}}]"#));
            }
            recs.push(r);
        }
        // files that overlap in time, and some records sent twice
        let b = bucket::open(tmp.path().join("bucket").to_str().unwrap()).unwrap();
        let mut c = Config::new(tmp.path().join("wal"));
        c.environment = "prod".into();
        let mut w = Writer::open(c, b.clone()).unwrap();
        let mut order: Vec<usize> = (0..recs.len()).collect();
        for i in (1..order.len()).rev() {
            order.swap(i, rnd(i as u64 + 1) as usize);
        }
        for chunk in order.chunks(300) {
            for &i in chunk {
                w.push(&recs[i]).unwrap();
                if i % 23 == 0 {
                    w.push(&recs[(i + 7) % recs.len()]).unwrap();
                }
                // a copy that differs, in another file
                if i % 31 == 0 {
                    let mut c = recs[(i + 3) % recs.len()].clone();
                    c.status = 299;
                    w.push(&c).unwrap();
                }
                // one that differs by its WAF verdict alone
                if i % 37 == 0 {
                    let mut c = recs[(i + 5) % recs.len()].clone();
                    c.waf_profile = Some("public".into());
                    c.waf_verdict = Some("blocked".into());
                    w.push(&c).unwrap();
                }
            }
            w.flush().await.unwrap();
        }
        let mut queries = vec![query()];
        let some = |v: &str| Some(v.to_string());
        for f in 0..21 {
            let mut q = query();
            match f {
                0 => q.route_id = some("r1"),
                1 => q.consumer = some("alice"),
                2 => q.client_ip = some("10.0.0.3"),
                3 => q.trace_id = Some(format!("{:032x}", 77)),
                4 => q.trace_id = Some(format!("{:032X}", 0xabc)),
                5 => q.trace_id = some("not-a-trace"),
                6 => q.method = some("GET"),
                7 => q.kind = some("stream"),
                8 => q.status = Some((500, 599)),
                9 => q.min_latency_ms = Some(2000.0),
                10 => q.text = some("FIND-me-42"),
                11 => q.text = some("\u{c9}T\u{c9}"),
                12 => q.text = some("k/"),
                13 => q.text = some("agent/7"),
                14 => {
                    q.host = some("api.test");
                    q.status = Some((404, 404));
                    q.text = some("10.9.0.");
                }
                15 => q.waf = some("events"),
                16 => q.waf = some("pass"),
                17 => {
                    q.waf = some("blocked");
                    q.waf_profile = some("public");
                }
                18 => q.waf_rule = Some(941101),
                19 => q.waf_rule = Some(94110),
                _ => q.text = some(""),
            }
            queries.push(q);
        }
        let mut q = query();
        q.from_ns = T0 - HOUR_NS / 2;
        q.to_ns = T0 + HOUR_NS / 3;
        queries.push(q);
        for base in queries {
            for limit in [1, 7, 50, 1000] {
                let mut q = Query {
                    limit,
                    ..base.clone()
                };
                let mut pages = 0;
                loop {
                    let got = run(&b, &q).await.unwrap();
                    let want = reference_run(&b, &q).await.unwrap();
                    let ids = |p: &Page| {
                        p.records
                            .iter()
                            .map(|r| (r.time_ns, r.id))
                            .collect::<Vec<_>>()
                    };
                    assert_eq!(ids(&got), ids(&want), "{q:?}");
                    assert_eq!(got.records, want.records, "{q:?}");
                    assert_eq!(got.next, want.next, "{q:?}");
                    pages += 1;
                    match got.next {
                        Some(n) if pages < 12 => q.before = Some(n),
                        _ => break,
                    }
                }
            }
        }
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

#[cfg(test)]
mod review65 {
    use super::tests::{rec, reference_run, store};
    use super::*;
    use object_store::ObjectStoreExt;
    const T: i64 = 1_797_933_600_000_000_000;
    fn base(limit: usize) -> Query {
        Query {
            environment: "prod".into(),
            from_ns: T,
            to_ns: T + HOUR_NS,
            limit,
            ..Query::default()
        }
    }
    async fn compare(b: &Bucket, q: &Query) -> Page {
        let p = run(b, q).await.unwrap();
        let r = reference_run(b, q).await.unwrap();
        assert_eq!(p.next, r.next);
        assert_eq!(p.records.len(), r.records.len());
        for (a, z) in p.records.iter().zip(&r.records) {
            assert_eq!(a, z);
        }
        p
    }
    #[tokio::test]
    async fn all_cursors_for_many_overlapping_files_and_resends() {
        let dir = tempfile::tempdir().unwrap();
        let mut v = Vec::new();
        for idx in 0..249u32 {
            let mut r = rec(idx, T + i64::from((idx * 17) % 4));
            r.service_id = (idx % 2 == 1).then(|| format!("s{}", idx % 3));
            r.id = (u128::MAX - u128::from(idx)) ^ (1 << 112);
            if idx % 13 == 0 {
                r.uri = Some("K cafÉ İ".into());
            }
            v.push(r);
        }
        v.extend_from_within(0..88);
        let b = store(dir.path(), &v, 17).await;
        for mut q in [
            base(13),
            Query {
                service_id: Some("s0".into()),
                ..base(4)
            },
            Query {
                text: Some("k CAFÉ".into()),
                ..base(1)
            },
            Query {
                text: Some("i\u{307}".into()),
                ..base(3)
            },
        ] {
            let mut count = 0;
            loop {
                let page = compare(&b, &q).await;
                count += page.records.len();
                if let Some(next) = page.next {
                    assert!(q.before.is_none_or(|c| next < c));
                    q.before = Some(next);
                } else {
                    break;
                }
            }
            assert_eq!(
                count,
                v[..249]
                    .iter()
                    .filter(|r| Query {
                        before: None,
                        ..q.clone()
                    }
                    .matches(r))
                    .count()
            );
        }
    }

    #[tokio::test]
    async fn multiple_groups_in_one_file_and_rare_old_match() {
        let dir = tempfile::tempdir().unwrap();
        let b = crate::logstore::bucket::open(dir.path().to_str().unwrap()).unwrap();
        let v: Vec<_> = (0..66_001).map(|n| rec(n, T + i64::from(n))).collect();
        let path = layout::hour(&b.prefix, "prod", T / HOUR_NS).join("a-1-2.parquet");
        let data = crate::logstore::parquet::encode(&v, vec![]).unwrap();
        b.store.put(&path, data.into()).await.unwrap();
        let p = compare(&b, &base(100)).await;
        eprintln!("one file with 2 groups {:?}", p.scanned);
        assert_eq!(
            (
                p.scanned.row_groups,
                p.scanned.row_groups_skipped,
                p.scanned.rows
            ),
            (2, 1, 465)
        );
        let p = compare(
            &b,
            &Query {
                before: Some((T + 65_548, u128::MAX, u64::MAX)),
                ..base(80)
            },
        )
        .await;
        assert_eq!(p.records.len(), 80);
        let p = compare(
            &b,
            &Query {
                text: Some("/ITEMS/8?".to_owned()),
                ..base(1)
            },
        )
        .await;
        assert_eq!(p.records[0].id, v[8].id);
        let p = compare(
            &b,
            &Query {
                trace_id: v[8].trace_id.clone(),
                ..base(1)
            },
        )
        .await;
        assert_eq!(p.records[0].id, v[8].id);
        eprintln!("trace {:?}", p.scanned);
    }

    #[tokio::test]
    async fn same_id_distinct_ns_in_one_millisecond() {
        let d = tempfile::tempdir().unwrap();
        let a = Record {
            id: Record::new_id(T + 10),
            ..rec(12, T + 10)
        };
        let z = Record {
            time_ns: T + 12,
            ..a.clone()
        };
        let b = store(d.path(), &[a, z, rec(1, T + 1)], 10).await;
        let q = base(2);
        for p in [
            reference_run(&b, &q).await.unwrap(),
            run(&b, &q).await.unwrap(),
        ] {
            eprintln!(
                "time/id {:?}, cursor {:?}",
                p.records
                    .iter()
                    .map(|r| (r.time_ns, r.id))
                    .collect::<Vec<_>>(),
                p.next
            );
        }
        compare(&b, &q).await;
    }

    #[tokio::test]
    async fn same_key_conflicting_payload_inside_one_batch() {
        let d = tempfile::tempdir().unwrap();
        let a = Record {
            id: Record::new_id(T + 10),
            ..rec(12, T + 10)
        };
        let z = Record {
            status: 503,
            ..a.clone()
        };
        let b = store(d.path(), &[a, z], 10).await;
        for limit in [1, 2] {
            let q = base(limit);
            eprintln!(
                "limit={limit} status old={} new={}",
                reference_run(&b, &q).await.unwrap().records[0].status,
                run(&b, &q).await.unwrap().records[0].status
            );
            compare(&b, &q).await;
        }
    }
}
