// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The compactor: once an hour is over (and has settled), its small files
//! (one per writer per flush) are merged into a few large ones, sorted
//! by time, with fresh statistics and bloom filters; reads of that hour then
//! open a handful of files instead of hundreds.
//!
//! Per hour, under a lease kept in the bucket ([`crate::logstore::lease`]):
//! 1. the files below the target size are read together, in time order
//!    (each is sorted: a k-way merge, a batch of each in memory), records
//!    seen twice dropped, and written to `c-{id}.parquet`, a new file each
//!    time the target size is reached;
//! 2. the manifest is written, naming the outputs and the files replaced
//!    ([`crate::logstore::manifest`]): readers switch at that moment;
//! 3. on a later pass, replaced files older than `delete_after` are deleted,
//!    and so are outputs of a compactor that died before its manifest.
//!
//! Records that arrive late (a log store that was cut from the bucket, or
//! restarted) land in an hour already compacted: the next pass merges them
//! with the outputs still below the target.

use std::collections::{BinaryHeap, VecDeque};
use std::sync::Arc;
use std::time::{Duration, Instant};

use ::parquet::arrow::async_reader::{ParquetRecordBatchStream, ParquetRecordBatchStreamBuilder};
use ::parquet::arrow::AsyncArrowWriter;
use futures::StreamExt;
use object_store::buffered::BufWriter;
use object_store::path::Path;
use object_store::{ObjectMeta, ObjectStore, ObjectStoreExt};

use crate::logstore::bucket::Bucket;
use crate::logstore::io::Reader;
use crate::logstore::layout::{self, COMPACTED, HOUR_NS, LEASE};
use crate::logstore::lease;
use crate::logstore::manifest::{self, Manifest, Replaced};
use crate::logstore::parquet::{self, records};
use crate::logstore::record::Record;

#[derive(Debug, Clone)]
pub struct Config {
    /// Environments to compact; empty: every one found in the bucket.
    pub environments: Vec<String>,
    /// How far back hours are looked at.
    pub lookback: Duration,
    /// How long after an hour ends it is left alone for late records.
    pub settle: Duration,
    /// Output files are cut at this size; files at or above it are kept.
    pub target_bytes: u64,
    /// How long replaced files stay for readers already reading them.
    pub delete_after: Duration,
    /// How long a lease holds.
    pub lease_ttl: Duration,
    /// This compactor's name in its leases.
    pub owner: String,
}

impl Default for Config {
    fn default() -> Config {
        Config {
            environments: vec![],
            lookback: Duration::from_secs(48 * 3600),
            settle: Duration::from_secs(3600),
            target_bytes: 128 << 20,
            delete_after: Duration::from_secs(600),
            lease_ttl: Duration::from_secs(900),
            owner: uuid::Uuid::new_v4().simple().to_string(),
        }
    }
}

/// What a pass did.
#[derive(Debug, Clone, Default, PartialEq, serde::Serialize)]
pub struct Report {
    pub hours: usize,
    pub compacted: usize,
    pub inputs: usize,
    pub outputs: usize,
    pub records: usize,
    pub deleted: usize,
    pub leased_elsewhere: usize,
}

fn ns(d: Duration) -> i64 {
    d.as_nanos().min(i64::MAX as u128) as i64
}

/// The environments under `{prefix}/logs/`.
pub async fn environments(bucket: &Bucket) -> Result<Vec<String>, String> {
    let dir = bucket.prefix.clone().join("logs");
    let list = bucket
        .store
        .list_with_delimiter(Some(&dir))
        .await
        .map_err(|e| format!("list {dir}: {e}"))?;
    Ok(list
        .common_prefixes
        .iter()
        .map(|p| layout::name(p).to_string())
        .collect())
}

/// One pass over the settled hours of the lookback window.
pub async fn pass(bucket: &Bucket, cfg: &Config, now_ns: i64) -> Result<Report, String> {
    let envs = if cfg.environments.is_empty() {
        environments(bucket).await?
    } else {
        cfg.environments.clone()
    };
    let last = (now_ns - ns(cfg.settle)).div_euclid(HOUR_NS) - 1;
    let first = (now_ns - ns(cfg.lookback)).div_euclid(HOUR_NS);
    let mut report = Report::default();
    // A pass may take long: each hour is leased, merged and cleaned up at
    // the time it is, not the pass's.
    let started = Instant::now();
    let clock = move || now_ns.saturating_add(ns(started.elapsed()));
    for env in &envs {
        for hour in first..=last {
            report.hours += 1;
            compact_hour(bucket, cfg, env, hour, &clock, &mut report).await?;
        }
    }
    Ok(report)
}

async fn compact_hour(
    bucket: &Bucket,
    cfg: &Config,
    env: &str,
    hour: i64,
    clock: &(dyn Fn() -> i64 + Sync),
    report: &mut Report,
) -> Result<(), String> {
    let now_ns = clock();
    let store = bucket.store.as_ref();
    let dir = layout::hour(&bucket.prefix, env, hour);
    let (m, files) = manifest::hour(store, &dir).await?;
    if !work(cfg, &m, &files, now_ns) {
        return Ok(());
    }
    let lease_path = dir.clone().join(LEASE);
    let Some(held) =
        lease::acquire(store, &lease_path, &cfg.owner, ns(cfg.lease_ttl), now_ns).await?
    else {
        report.leased_elsewhere += 1;
        return Ok(());
    };
    let result = compact_leased(bucket, cfg, env, &dir, &held, clock, report).await;
    lease::release(store, &held).await;
    result
}

/// Files below the target size, to merge.
fn inputs<'a>(cfg: &Config, m: &Manifest, files: &'a [ObjectMeta]) -> Vec<&'a ObjectMeta> {
    m.live(files)
        .into_iter()
        .filter(|f| f.size < cfg.target_bytes)
        .collect()
}

/// Whether an hour has something to merge or to delete.
fn work(cfg: &Config, m: &Manifest, files: &[ObjectMeta], now_ns: i64) -> bool {
    inputs(cfg, m, files).len() >= 2 || !garbage(cfg, m, files, now_ns).is_empty()
}

/// Files to delete: replaced long enough ago (outputs merged again too),
/// or outputs no manifest knows (a compactor that died before writing it).
fn garbage(cfg: &Config, m: &Manifest, files: &[ObjectMeta], now_ns: i64) -> Vec<ObjectMeta> {
    files
        .iter()
        .filter(|f| layout::is_data(&f.location))
        .filter(|f| {
            let name = layout::name(&f.location);
            let v = manifest::version(f);
            if let Some(r) = m.replaced.iter().find(|r| r.name == name && r.version == v) {
                return r.at_ns + ns(cfg.delete_after) <= now_ns;
            }
            if name.starts_with(COMPACTED) && !m.outputs.iter().any(|o| o == name) {
                let modified = f.last_modified.timestamp_nanos_opt().unwrap_or(i64::MAX);
                return modified + ns(cfg.lease_ttl) <= now_ns;
            }
            false
        })
        .cloned()
        .collect()
}

async fn compact_leased(
    bucket: &Bucket,
    cfg: &Config,
    env: &str,
    dir: &Path,
    held: &lease::Lease,
    clock: &(dyn Fn() -> i64 + Sync),
    report: &mut Report,
) -> Result<(), String> {
    let store = bucket.store.as_ref();
    let now_ns = clock();
    // Read again: another compactor may have finished before the lease.
    let (mut m, files, mut base) = manifest::hour_for_update(store, dir).await?;
    let ins: Vec<ObjectMeta> = inputs(cfg, &m, &files).into_iter().cloned().collect();
    if ins.len() >= 2 {
        let (outputs, n) = merge(bucket, cfg, env, dir, &ins).await?;
        let now_ns = clock();
        if !held.held_at(now_ns) {
            log::warn!(
                "log store: compacting {dir} took past its lease; \
                 its outputs are left to be deleted"
            );
            return Ok(());
        }
        let n_outputs = outputs.len();
        for f in &ins {
            let name = layout::name(&f.location).to_string();
            m.outputs.retain(|o| *o != name);
            m.replaced.push(Replaced {
                name,
                version: manifest::version(f),
                at_ns: now_ns,
            });
        }
        m.outputs.extend(outputs);
        m.version = 1;
        match manifest::save(store, dir, &m, &base).await? {
            manifest::Saved::Published(v) => base = v,
            manifest::Saved::Superseded => {
                log::warn!(
                    "log store: another compactor published {dir} meanwhile; \
                     these outputs are left to be deleted"
                );
                return Ok(());
            }
        }
        report.compacted += 1;
        report.inputs += ins.len();
        report.outputs += n_outputs;
        report.records += n;
    }
    let trash = garbage(cfg, &m, &files, now_ns);
    if !trash.is_empty() && held.held_at(clock()) {
        for f in &trash {
            match store.delete(&f.location).await {
                Ok(()) | Err(object_store::Error::NotFound { .. }) => report.deleted += 1,
                Err(e) => return Err(format!("delete {}: {e}", f.location)),
            }
        }
        let gone: Vec<(String, String)> = trash
            .iter()
            .map(|f| (layout::name(&f.location).to_string(), manifest::version(f)))
            .collect();
        let before = m.replaced.len();
        m.replaced
            .retain(|r| !gone.iter().any(|(n, v)| *n == r.name && *v == r.version));
        // Superseded: the successor's manifest lists them still; it drops
        // them on its own cleanup, as they are gone.
        if m.replaced.len() != before && held.held_at(clock()) {
            manifest::save(store, dir, &m, &base).await?;
        }
    }
    Ok(())
}

/// One input being merged: its stream and the records read ahead.
struct Input {
    stream: ParquetRecordBatchStream<Reader>,
    ahead: VecDeque<Record>,
}

impl Input {
    async fn next(&mut self) -> Result<Option<Record>, String> {
        while self.ahead.is_empty() {
            match self.stream.next().await {
                Some(batch) => {
                    self.ahead = records(&batch.map_err(|e| e.to_string())?)?.into();
                }
                None => return Ok(None),
            }
        }
        Ok(self.ahead.pop_front())
    }
}

/// Merges `inputs` into new outputs; their names and the records written.
async fn merge(
    bucket: &Bucket,
    cfg: &Config,
    env: &str,
    dir: &Path,
    inputs: &[ObjectMeta],
) -> Result<(Vec<String>, usize), String> {
    let mut streams = Vec::with_capacity(inputs.len());
    for f in inputs {
        let reader = Reader::new(bucket.store.clone(), f);
        let stream = ParquetRecordBatchStreamBuilder::new(reader)
            .await
            .map_err(|e| format!("{}: {e}", f.location))?
            .with_batch_size(1024)
            .build()
            .map_err(|e| format!("{}: {e}", f.location))?;
        streams.push(Input {
            stream,
            ahead: VecDeque::new(),
        });
    }
    // Min-heap on (time, id, input).
    let mut heap = BinaryHeap::new();
    let mut heads: Vec<Option<Record>> = Vec::with_capacity(streams.len());
    for (i, s) in streams.iter_mut().enumerate() {
        let r = s.next().await?;
        if let Some(r) = &r {
            heap.push(std::cmp::Reverse((r.time_ns, r.id, i)));
        }
        heads.push(r);
    }
    let mut out = Output::new(bucket.store.clone(), cfg, env, dir, inputs.len());
    // a record is its place, as for the query: of copies of a time and id,
    // each that differs is written once, whatever input it is in
    let mut last = None;
    let mut seen: Vec<u64> = vec![];
    let mut written = 0;
    while let Some(std::cmp::Reverse((_, _, i))) = heap.pop() {
        let Some(r) = heads[i].take() else { continue };
        if last != Some((r.time_ns, r.id)) {
            last = Some((r.time_ns, r.id));
            seen.clear();
        }
        let digest = r.digest();
        if !seen.contains(&digest) {
            seen.push(digest);
            out.push(r).await?;
            written += 1;
        }
        let next = streams[i].next().await?;
        if let Some(n) = &next {
            heap.push(std::cmp::Reverse((n.time_ns, n.id, i)));
        }
        heads[i] = next;
    }
    Ok((out.finish().await?, written))
}

/// The outputs being written.
struct Output {
    store: Arc<dyn ObjectStore>,
    target: u64,
    dir: Path,
    metadata: Vec<(String, String)>,
    rows: Vec<Record>,
    writer: Option<(String, AsyncArrowWriter<BufWriter>)>,
    done: Vec<String>,
}

impl Output {
    fn new(
        store: Arc<dyn ObjectStore>,
        cfg: &Config,
        env: &str,
        dir: &Path,
        inputs: usize,
    ) -> Output {
        Output {
            store,
            target: cfg.target_bytes,
            dir: dir.clone(),
            metadata: vec![
                ("fuseone.environment".into(), env.into()),
                ("fuseone.compacted_from".into(), inputs.to_string()),
                ("fuseone.compactor".into(), cfg.owner.clone()),
            ],
            rows: Vec::with_capacity(ROWS),
            writer: None,
            done: vec![],
        }
    }

    async fn push(&mut self, r: Record) -> Result<(), String> {
        self.rows.push(r);
        if self.rows.len() >= ROWS {
            self.write().await?;
        }
        Ok(())
    }

    async fn write(&mut self) -> Result<(), String> {
        if self.rows.is_empty() {
            return Ok(());
        }
        if self.writer.is_none() {
            let name = format!("{COMPACTED}{}.parquet", uuid::Uuid::new_v4().simple());
            let path = self.dir.clone().join(name.as_str());
            let w = AsyncArrowWriter::try_new(
                BufWriter::new(self.store.clone(), path),
                parquet::schema(),
                Some(parquet::properties(self.metadata.clone())),
            )
            .map_err(|e| e.to_string())?;
            self.writer = Some((name, w));
        }
        let batch = parquet::batch(&self.rows)?;
        self.rows.clear();
        let (_, w) = self.writer.as_mut().expect("opened above");
        w.write(&batch).await.map_err(|e| e.to_string())?;
        // Close at a row group's end, once the file is big enough.
        w.flush().await.map_err(|e| e.to_string())?;
        if w.bytes_written() as u64 >= self.target {
            self.close().await?;
        }
        Ok(())
    }

    async fn close(&mut self) -> Result<(), String> {
        if let Some((name, w)) = self.writer.take() {
            w.close().await.map_err(|e| format!("write {name}: {e}"))?;
            self.done.push(name);
        }
        Ok(())
    }

    async fn finish(mut self) -> Result<Vec<String>, String> {
        self.write().await?;
        self.close().await?;
        Ok(self.done)
    }
}

/// Rows per row group of an output.
const ROWS: usize = 65_536;

#[cfg(test)]
mod tests {
    use super::*;
    use crate::logstore::query::tests::{rec, store};
    use crate::logstore::query::{run, Query};

    const T0: i64 = 1_797_933_600 * 1_000_000_000; // 2026-12-22T10:00:00Z
    const MIN: i64 = 60_000_000_000;

    fn cfg() -> Config {
        Config {
            environments: vec!["prod".into()],
            ..Default::default()
        }
    }

    fn all() -> Query {
        Query {
            environment: "prod".into(),
            from_ns: T0 - 24 * HOUR_NS,
            to_ns: T0 + 24 * HOUR_NS,
            limit: 1_000_000,
            ..Default::default()
        }
    }

    async fn names(b: &Bucket, hour: i64) -> Vec<String> {
        let dir = layout::hour(&b.prefix, "prod", hour);
        let (_, files) = manifest::hour(b.store.as_ref(), &dir).await.unwrap();
        let mut v: Vec<String> = files
            .iter()
            .map(|f| layout::name(&f.location).to_string())
            .collect();
        v.sort();
        v
    }

    #[tokio::test]
    async fn an_hours_files_become_one_and_reads_stay_the_same() {
        let tmp = tempfile::tempdir().unwrap();
        // 10:00 to 10:59, flushed every 6 records: 10 files.
        let recs: Vec<Record> = (0..60).map(|i| rec(i, T0 + i64::from(i) * MIN)).collect();
        let b = store(tmp.path(), &recs, 6).await;
        let h = T0 / HOUR_NS;
        assert_eq!(names(&b, h).await.len(), 10);
        let before = run(&b, &all()).await.unwrap().records;

        // 10:59 + settle (1h) not reached: nothing.
        let r = pass(&b, &cfg(), T0 + HOUR_NS + 30 * MIN).await.unwrap();
        assert_eq!(r.compacted, 0);

        let now = T0 + 2 * HOUR_NS + MIN;
        let r = pass(&b, &cfg(), now).await.unwrap();
        assert_eq!(
            (r.compacted, r.inputs, r.outputs, r.records),
            (1, 10, 1, 60)
        );
        let files = names(&b, h).await;
        assert_eq!(files.len(), 12, "{files:?}"); // 10 replaced, 1 output, manifest
        let page = run(&b, &all()).await.unwrap();
        assert_eq!(page.records, before);
        assert_eq!(page.scanned.files, 1);

        // Too early to delete; later, deleted.
        let r = pass(&b, &cfg(), now + MIN).await.unwrap();
        assert_eq!((r.compacted, r.deleted), (0, 0));
        let r = pass(&b, &cfg(), now + 11 * MIN).await.unwrap();
        assert_eq!((r.compacted, r.deleted), (0, 10));
        let files = names(&b, h).await;
        assert_eq!(files.len(), 2, "{files:?}");
        assert!(files[0].starts_with("_compacted"));
        assert!(files[1].starts_with("c-"));
        let dir = layout::hour(&b.prefix, "prod", h);
        let (m, _) = manifest::hour(b.store.as_ref(), &dir).await.unwrap();
        assert!(m.replaced.is_empty());
        assert_eq!(run(&b, &all()).await.unwrap().records, before);
        // Nothing left to do.
        assert_eq!(pass(&b, &cfg(), now + 20 * MIN).await.unwrap().compacted, 0);
    }

    #[tokio::test]
    async fn late_records_and_uploads_again_are_merged_once() {
        let tmp = tempfile::tempdir().unwrap();
        let recs: Vec<Record> = (0..20).map(|i| rec(i, T0 + i64::from(i) * MIN)).collect();
        let b = store(tmp.path(), &recs[..10], 5).await;
        let now = T0 + 3 * HOUR_NS;
        pass(&b, &cfg(), now).await.unwrap();
        // A late flush, and a writer's file sent again (same name, more
        // records) after its first version was compacted.
        let dir = layout::hour(&b.prefix, "prod", T0 / HOUR_NS);
        let late = parquet::encode(&recs[10..15], vec![]).unwrap();
        b.store
            .put(&dir.clone().join("late-0-0.parquet"), late.into())
            .await
            .unwrap();
        let (m, files) = manifest::hour(b.store.as_ref(), &dir).await.unwrap();
        let first = files
            .iter()
            .find(|f| {
                m.replaced
                    .iter()
                    .any(|r| r.name == layout::name(&f.location))
            })
            .unwrap();
        let again = parquet::encode(&[&recs[..5], &recs[15..20]].concat(), vec![]).unwrap();
        b.store.put(&first.location, again.into()).await.unwrap();

        let ids = |p: Vec<Record>| {
            let mut v: Vec<u128> = p.iter().map(|r| r.id).collect();
            v.sort();
            v
        };
        let want = ids(recs.clone());
        assert_eq!(ids(run(&b, &all()).await.unwrap().records), want);
        let r = pass(&b, &cfg(), now + MIN).await.unwrap();
        assert_eq!((r.compacted, r.inputs, r.records), (1, 3, 20));
        let page = run(&b, &all()).await.unwrap();
        assert_eq!(ids(page.records), want);
        assert_eq!(page.scanned.files, 1);
    }

    /// A record is its place (time, id, digest), as the query's cursor:
    /// the same id at another time is another record, copies that are the
    /// same are one, and copies that differ are each a record, whatever
    /// file holds them, before and after the compactor.
    #[tokio::test]
    async fn conflicting_copies_read_the_same_before_and_after() {
        let tmp = tempfile::tempdir().unwrap();
        let x = Record {
            id: Record::new_id(T0 + 10),
            ..rec(1, T0 + 10)
        };
        let resent = Record {
            status: 503,
            ..x.clone()
        };
        let later = Record {
            time_ns: T0 + 12,
            ..x.clone()
        };
        let b = store(tmp.path(), &[x.clone(), rec(2, T0 + 1)], 10).await;
        let dir = layout::hour(&b.prefix, "prod", T0 / HOUR_NS);
        // x sent again as it was (one record) and as it was not (another)
        let other = parquet::encode(&[x.clone(), resent.clone(), later.clone()], vec![]).unwrap();
        b.store
            // before any writer's name ('-' sorts before letters and digits)
            .put(&dir.clone().join("0-0-0.parquet"), other.into())
            .await
            .unwrap();
        let read = |limit| {
            let b = b.clone();
            async move { run(&b, &Query { limit, ..all() }).await.unwrap().records }
        };
        let before = read(1000).await;
        // the two of T0 + 10 by their digest, whichever file holds them
        let mut want = vec![later, x, resent, rec(2, T0 + 1)];
        want.sort_by_key(|r| std::cmp::Reverse(r.place()));
        assert_eq!(before, want);
        for limit in [1, 2, 3] {
            assert_eq!(read(limit).await, before[..limit]);
        }
        let r = pass(&b, &cfg(), T0 + 3 * HOUR_NS).await.unwrap();
        assert_eq!((r.compacted, r.records), (1, 4));
        assert_eq!(read(1000).await, before);
    }

    #[tokio::test]
    async fn outputs_without_a_manifest_are_ignored_then_deleted() {
        let tmp = tempfile::tempdir().unwrap();
        let recs: Vec<Record> = (0..4).map(|i| rec(i, T0 + i64::from(i) * MIN)).collect();
        let b = store(tmp.path(), &recs, 4).await;
        let dir = layout::hour(&b.prefix, "prod", T0 / HOUR_NS);
        let orphan = parquet::encode(&recs, vec![]).unwrap();
        b.store
            .put(&dir.clone().join("c-dead.parquet"), orphan.into())
            .await
            .unwrap();
        assert_eq!(run(&b, &all()).await.unwrap().records.len(), 4);
        // Long after the orphan was written (its time is the wall clock's).
        let now = layout::parse_time("2030-01-01").unwrap();
        let mut c = cfg();
        c.settle = Duration::from_nanos((now - T0 - 2 * HOUR_NS) as u64);
        c.lookback = c.settle + Duration::from_secs(3 * 3600);
        let r = pass(&b, &c, now).await.unwrap();
        assert_eq!((r.compacted, r.deleted), (0, 1));
        assert_eq!(names(&b, T0 / HOUR_NS).await.len(), 1);
    }

    // An output merged again with late records is replaced like any file:
    // readers on the manifest before keep it for `delete_after`, however
    // old it is.
    #[tokio::test]
    async fn an_output_merged_again_stays_for_its_readers() {
        let tmp = tempfile::tempdir().unwrap();
        let recs: Vec<Record> = (0..8).map(|i| rec(i, T0 + i64::from(i) * MIN)).collect();
        let b = store(tmp.path(), &recs[..4], 2).await;
        // Far past the files' wall-clock times, as in production a day on.
        let now = layout::parse_time("2030-01-01").unwrap();
        let mut c = cfg();
        c.settle = Duration::from_nanos((now - T0 - 2 * HOUR_NS) as u64);
        c.lookback = c.settle + Duration::from_secs(3 * 3600);
        assert_eq!(pass(&b, &c, now).await.unwrap().compacted, 1);
        let h = T0 / HOUR_NS;
        let dir = layout::hour(&b.prefix, "prod", h);
        let (m, _) = manifest::hour(b.store.as_ref(), &dir).await.unwrap();
        let first = m.outputs[0].clone();
        // Late records, then a second merge with the first output.
        let late = parquet::encode(&recs[4..], vec![]).unwrap();
        b.store
            .put(&dir.clone().join("late-0-0.parquet"), late.into())
            .await
            .unwrap();
        let r = pass(&b, &c, now + 11 * MIN).await.unwrap();
        assert_eq!(r.compacted, 1);
        assert!(
            names(&b, h).await.contains(&first),
            "replaced output deleted at once"
        );
        let r = pass(&b, &c, now + 22 * MIN).await.unwrap();
        assert!(r.deleted >= 2, "{r:?}");
        assert!(!names(&b, h).await.contains(&first));
        assert_eq!(run(&b, &all()).await.unwrap().records.len(), 8);
    }

    // A compactor that ran past its lease publishes nothing: another may
    // hold the hour by then. Its outputs are left as orphans.
    #[tokio::test]
    async fn a_compactor_past_its_lease_publishes_nothing() {
        let tmp = tempfile::tempdir().unwrap();
        let recs: Vec<Record> = (0..4).map(|i| rec(i, T0 + i64::from(i) * MIN)).collect();
        let b = store(tmp.path(), &recs, 1).await;
        let mut c = cfg();
        c.lease_ttl = Duration::from_nanos(1);
        let r = pass(&b, &c, T0 + 3 * HOUR_NS).await.unwrap();
        assert_eq!(r.compacted, 0, "{r:?}");
        let dir = layout::hour(&b.prefix, "prod", T0 / HOUR_NS);
        let (m, _) = manifest::hour(b.store.as_ref(), &dir).await.unwrap();
        assert_eq!(m, Manifest::default());
        assert_eq!(run(&b, &all()).await.unwrap().records.len(), 4);
    }

    #[tokio::test]
    async fn a_leased_hour_is_left_to_its_holder() {
        let tmp = tempfile::tempdir().unwrap();
        let recs: Vec<Record> = (0..4).map(|i| rec(i, T0 + i64::from(i) * MIN)).collect();
        let b = store(tmp.path(), &recs, 1).await;
        let now = T0 + 3 * HOUR_NS;
        let dir = layout::hour(&b.prefix, "prod", T0 / HOUR_NS);
        let held = lease::acquire(
            b.store.as_ref(),
            &dir.clone().join(LEASE),
            "other",
            HOUR_NS,
            now,
        )
        .await
        .unwrap();
        assert!(held.is_some());
        let r = pass(&b, &cfg(), now).await.unwrap();
        assert_eq!((r.compacted, r.leased_elsewhere), (0, 1));
    }

    #[tokio::test]
    async fn outputs_are_cut_at_the_target_size() {
        // Inputs below the target, outputs cut at a row group past it.
        let mut c = cfg();
        c.target_bytes = 400_000;
        let tmp2 = tempfile::tempdir().unwrap();
        let recs: Vec<Record> = (0..140_000)
            .map(|i| rec(i, T0 + i64::from(i) * 10_000_000))
            .collect();
        let b = store(tmp2.path(), &recs, 3_500).await;
        let r = pass(&b, &c, T0 + 3 * HOUR_NS).await.unwrap();
        assert_eq!((r.inputs, r.records), (40, 140_000));
        assert_eq!(r.outputs, 3, "{r:?}");
        let page = run(&b, &all()).await.unwrap();
        assert_eq!(page.records.len(), 140_000);
        assert_eq!(page.scanned.files, 3);
    }

    /// A bucket that lets another compactor take an hour over right before
    /// a manifest is written: the write is stalled while it publishes.
    struct Stalled {
        inner: Arc<object_store::memory::InMemory>,
        meanwhile: std::sync::Mutex<Option<futures::future::BoxFuture<'static, ()>>>,
    }

    impl std::fmt::Debug for Stalled {
        fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
            write!(f, "Stalled")
        }
    }

    impl std::fmt::Display for Stalled {
        fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
            write!(f, "Stalled")
        }
    }

    #[async_trait::async_trait]
    impl ObjectStore for Stalled {
        async fn put_opts(
            &self,
            location: &Path,
            payload: object_store::PutPayload,
            opts: object_store::PutOptions,
        ) -> object_store::Result<object_store::PutResult> {
            if layout::name(location) == manifest_name() {
                let taken = self.meanwhile.lock().unwrap().take();
                if let Some(other) = taken {
                    other.await;
                }
            }
            self.inner.put_opts(location, payload, opts).await
        }
        async fn put_multipart_opts(
            &self,
            location: &Path,
            opts: object_store::PutMultipartOptions,
        ) -> object_store::Result<Box<dyn object_store::MultipartUpload>> {
            self.inner.put_multipart_opts(location, opts).await
        }
        async fn get_opts(
            &self,
            location: &Path,
            options: object_store::GetOptions,
        ) -> object_store::Result<object_store::GetResult> {
            self.inner.get_opts(location, options).await
        }
        fn delete_stream(
            &self,
            locations: futures::stream::BoxStream<'static, object_store::Result<Path>>,
        ) -> futures::stream::BoxStream<'static, object_store::Result<Path>> {
            self.inner.delete_stream(locations)
        }
        fn list(
            &self,
            prefix: Option<&Path>,
        ) -> futures::stream::BoxStream<'static, object_store::Result<ObjectMeta>> {
            self.inner.list(prefix)
        }
        async fn list_with_delimiter(
            &self,
            prefix: Option<&Path>,
        ) -> object_store::Result<object_store::ListResult> {
            self.inner.list_with_delimiter(prefix).await
        }
        async fn copy_opts(
            &self,
            from: &Path,
            to: &Path,
            options: object_store::CopyOptions,
        ) -> object_store::Result<()> {
            self.inner.copy_opts(from, to, options).await
        }
    }

    fn manifest_name() -> &'static str {
        crate::logstore::layout::MANIFEST
    }

    // A's lease runs out while its manifest write is stalled in the store;
    // B takes the hour over and publishes first. A's write must not land:
    // B keeps the lease and its manifest, and reads stay whole.
    #[tokio::test]
    async fn a_stalled_publish_does_not_replace_its_successors_manifest() {
        use object_store::ObjectStoreExt;
        let tmp = tempfile::tempdir().unwrap();
        let recs: Vec<Record> = (0..4).map(|i| rec(i, T0 + i64::from(i) * MIN)).collect();
        let local = store(tmp.path(), &recs, 1).await;
        let inner = Arc::new(object_store::memory::InMemory::new());
        {
            use futures::TryStreamExt;
            let all: Vec<ObjectMeta> = local.store.list(None).try_collect().await.unwrap();
            for f in all {
                let bytes = local
                    .store
                    .get(&f.location)
                    .await
                    .unwrap()
                    .bytes()
                    .await
                    .unwrap();
                inner.put(&f.location, bytes.into()).await.unwrap();
            }
        }
        let dir = layout::hour(&local.prefix, "prod", T0 / HOUR_NS);
        let now = T0 + 3 * HOUR_NS;
        let later = now + 2 * ns(cfg().lease_ttl);
        let b_manifest = Manifest {
            version: 1,
            outputs: vec!["c-b.parquet".into()],
            replaced: vec![],
        };
        let meanwhile = {
            let (inner, dir, b_manifest) = (inner.clone(), dir.clone(), b_manifest.clone());
            Box::pin(async move {
                let s = inner.as_ref();
                let b = lease::acquire(s, &dir.clone().join(LEASE), "B", HOUR_NS, later)
                    .await
                    .unwrap();
                assert!(b.is_some(), "A's lease ran out");
                let (_, _, base) = manifest::hour_for_update(s, &dir).await.unwrap();
                s.put(&dir.clone().join("c-b.parquet"), "b".into())
                    .await
                    .unwrap();
                let saved = manifest::save(s, &dir, &b_manifest, &base).await.unwrap();
                assert!(matches!(saved, manifest::Saved::Published(_)));
            }) as futures::future::BoxFuture<'static, ()>
        };
        let racing = Bucket {
            store: Arc::new(Stalled {
                inner: inner.clone(),
                meanwhile: std::sync::Mutex::new(Some(meanwhile)),
            }),
            prefix: local.prefix.clone(),
            url: "memory://".into(),
        };
        let r = pass(&racing, &cfg(), now).await.unwrap();
        assert_eq!(r.compacted, 0, "{r:?}");
        let (m, _) = manifest::hour(inner.as_ref(), &dir).await.unwrap();
        assert_eq!(m, b_manifest, "A replaced B's manifest");
        let c = lease::acquire(inner.as_ref(), &dir.clone().join(LEASE), "C", 1, later + 1)
            .await
            .unwrap();
        assert!(c.is_none(), "B no longer holds the hour");
    }
}

/// Against a real store: `FUSEONE_GW_TEST_LOG_STORE=s3://bucket/prefix`
/// with the store's AWS_* variables, then `cargo test -- --ignored s3`.
#[cfg(test)]
mod s3 {
    use super::*;
    use crate::logstore::query::tests::rec;
    use crate::logstore::query::{run, Query};
    use crate::logstore::writer::{Config as WriterConfig, Writer};

    const T0: i64 = 1_797_933_600 * 1_000_000_000;
    const MIN: i64 = 60_000_000_000;

    #[tokio::test]
    #[ignore]
    async fn compaction_against_a_real_store() {
        let url = std::env::var("FUSEONE_GW_TEST_LOG_STORE").expect("FUSEONE_GW_TEST_LOG_STORE");
        let env = format!("test-{}", uuid::Uuid::new_v4().simple());
        let b = crate::logstore::bucket::open(&url).unwrap();
        let tmp = tempfile::tempdir().unwrap();
        let mut wc = WriterConfig::new(tmp.path().join("wal"));
        wc.environment = env.clone();
        let mut w = Writer::open(wc, b.clone()).unwrap();
        let recs: Vec<Record> = (0..600)
            .map(|i| rec(i, T0 + i64::from(i) * 5_000_000_000))
            .collect();
        for chunk in recs.chunks(50) {
            for r in chunk {
                w.push(r).unwrap();
            }
            w.flush().await.unwrap();
        }
        let q = Query {
            environment: env.clone(),
            from_ns: T0,
            to_ns: T0 + HOUR_NS,
            limit: 10_000,
            ..Default::default()
        };
        let before = run(&b, &q).await.unwrap();
        assert_eq!((before.records.len(), before.scanned.files), (600, 12));

        // The lease: conditional create, refused, taken over when expired.
        let dir = layout::hour(&b.prefix, &env, T0 / HOUR_NS);
        let lp = dir.clone().join(LEASE);
        let s = b.store.as_ref();
        let held = lease::acquire(s, &lp, "x", MIN, T0).await.unwrap();
        assert!(held.is_some());
        assert_eq!(
            lease::acquire(s, &lp, "y", MIN, T0 + 1).await.unwrap(),
            None
        );
        let y = lease::acquire(s, &lp, "y", MIN, T0 + 2 * MIN)
            .await
            .unwrap();
        assert!(y.is_some());
        lease::release(s, &y.unwrap()).await;

        let cfg = Config {
            environments: vec![env.clone()],
            lookback: Duration::from_secs(4 * 3600),
            ..Default::default()
        };
        let now = T0 + 3 * HOUR_NS;
        let r = pass(&b, &cfg, now).await.unwrap();
        assert_eq!(
            (r.compacted, r.inputs, r.outputs, r.records),
            (1, 12, 1, 600)
        );
        let after = run(&b, &q).await.unwrap();
        assert_eq!(after.records, before.records);
        assert_eq!(after.scanned.files, 1);
        let r = pass(&b, &cfg, now + 11 * MIN).await.unwrap();
        assert_eq!(r.deleted, 12);
        assert_eq!(run(&b, &q).await.unwrap().records, before.records);

        // Clean up.
        use futures::TryStreamExt;
        let prefix = layout::environment(&b.prefix, &env);
        let all: Vec<ObjectMeta> = b.store.list(Some(&prefix)).try_collect().await.unwrap();
        for f in all {
            b.store.delete(&f.location).await.unwrap();
        }
    }
}

#[cfg(test)]
mod review_0491608 {
    use super::*;
    use crate::logstore::query::tests::rec;
    use crate::logstore::query::{run, Query};
    const T: i64 = 1_797_933_600_000_000_000;
    fn base(limit: usize) -> Query {
        Query {
            environment: "prod".into(),
            from_ns: T,
            to_ns: T + HOUR_NS,
            limit,
            ..Default::default()
        }
    }
    fn cfg() -> Config {
        Config {
            environments: vec!["prod".into()],
            ..Default::default()
        }
    }
    fn record(n: u32, offset: i64, status: u16) -> Record {
        let mut r = rec(n, T + offset);
        r.id = Record::new_id(T + offset);
        r.status = status;
        r.route_id = Some(format!("r{status}"));
        r.uri = Some(format!("/status/{status}"));
        r
    }
    async fn write(b: &Bucket, name: &str, items: &[Record]) -> u64 {
        let path = layout::hour(&b.prefix, "prod", T / HOUR_NS).join(name);
        let bytes = parquet::encode(items, vec![]).unwrap();
        let size = bytes.len() as u64;
        b.store.put(&path, bytes.into()).await.unwrap();
        size
    }
    fn pair() -> (Record, Record) {
        let x = record(11, 10000, 200);
        let mut loser = record(22, 10000, 503);
        loser.id = x.id;
        (x, loser)
    }

    async fn conflicting_filter(which: &str) {
        let tmp = tempfile::tempdir().unwrap();
        let b = crate::logstore::bucket::open(tmp.path().to_str().unwrap()).unwrap();
        let (x, other) = pair();
        let y = record(33, 1, 503);
        write(&b, "2-1-2.parquet", &[other.clone(), y.clone()]).await;
        write(&b, "1-1-2.parquet", std::slice::from_ref(&x)).await;
        let unfiltered = run(&b, &base(1)).await.unwrap();
        // no copy wins: the two of a time and id are two records, in the
        // order of their digests
        let newest = std::cmp::max_by_key(x.clone(), other.clone(), Record::place);
        assert_eq!(unfiltered.records, vec![newest]);
        let mut q = base(1);
        match which {
            "status" => q.status = Some((503, 503)),
            "route" => q.route_id = Some("r503".into()),
            "text" => q.text = Some("/status/503".into()),
            _ => unreachable!(),
        }
        let before = run(&b, &q).await.unwrap();
        let rep = pass(&b, &cfg(), T + 3 * HOUR_NS).await.unwrap();
        assert_eq!((rep.compacted, rep.records), (1, 3));
        let after = run(&b, &q).await.unwrap();
        let read = |p: &crate::logstore::query::Page| {
            p.records
                .iter()
                .map(|r| (r.time_ns - T, r.status))
                .collect::<Vec<_>>()
        };
        eprintln!(
            "{which} unfiltered={:?} before={:?} after={:?} skipped_before={} cursor_changed={}",
            read(&unfiltered),
            read(&before),
            read(&after),
            before.scanned.row_groups_skipped,
            before.next != after.next
        );
        // the 503 copy is a record of its own: the filter finds it, before
        // and after the compactor, whatever the other copy holds
        assert_eq!(after.records, vec![other]);
        assert_eq!(before.records, after.records);
        assert_eq!(read(&before), read(&after));
        assert_eq!(before.next, after.next);
    }

    #[tokio::test]
    async fn status_before_and_after() {
        conflicting_filter("status").await;
    }
    #[tokio::test]
    async fn route_before_and_after() {
        conflicting_filter("route").await;
    }
    #[tokio::test]
    async fn text_before_and_after() {
        conflicting_filter("text").await;
    }

    #[tokio::test]
    async fn partial_compaction_must_preserve_unfiltered_winner() {
        let tmp = tempfile::tempdir().unwrap();
        let b = crate::logstore::bucket::open(tmp.path().to_str().unwrap()).unwrap();
        let (x, other) = pair();
        let a = write(&b, "1-1-2.parquet", std::slice::from_ref(&x)).await;
        let mut large: Vec<_> = (0..128)
            .map(|i| record(i, i64::from(i) + 20, 204))
            .collect();
        large.push(other.clone());
        let big = write(&b, "2-1-2.parquet", &large).await;
        let z = write(&b, "3-1-2.parquet", &[record(40, 1, 201)]).await;
        assert!(a.max(z) < big);
        let config = Config {
            target_bytes: big,
            ..cfg()
        };
        let before = run(&b, &base(1)).await.unwrap();
        assert_eq!(
            before.records,
            vec![std::cmp::max_by_key(x, other, Record::place)]
        );
        let rep = pass(&b, &config, T + 3 * HOUR_NS).await.unwrap();
        assert_eq!((rep.compacted, rep.inputs, rep.outputs), (1, 2, 1));
        let after = run(&b, &base(1)).await.unwrap();
        let (m, files) = manifest::hour(
            b.store.as_ref(),
            &layout::hour(&b.prefix, "prod", T / HOUR_NS),
        )
        .await
        .unwrap();
        let names: Vec<_> = m
            .live(&files)
            .iter()
            .map(|f| layout::name(&f.location).to_owned())
            .collect();
        eprintln!("input sizes {a}/{big}/{z}, target={big}, live={names:?}, status {} -> {}, same cursor={}",before.records[0].status,after.records[0].status,before.next==after.next);
        assert_eq!(before.next, after.next);
        assert_eq!(before.records[0].status, after.records[0].status);
        assert_eq!(before.records, after.records);
    }

    async fn walk(b: &Bucket, limit: usize) -> Vec<Record> {
        let mut q = base(limit);
        let mut out = vec![];
        loop {
            let page = run(b, &q).await.unwrap();
            out.extend(page.records);
            if let Some(next) = page.next {
                assert!(q.before.is_none_or(|p| next < p));
                q.before = Some(next);
            } else {
                break;
            }
        }
        out
    }

    #[tokio::test]
    async fn same_id_two_instants_and_identical_resends_on_all_pages() {
        let tmp = tempfile::tempdir().unwrap();
        let b = crate::logstore::bucket::open(tmp.path().to_str().unwrap()).unwrap();
        let (x, other) = pair();
        let later = Record {
            time_ns: x.time_ns + 2,
            ..x.clone()
        };
        let y = record(3, 1, 302);
        write(
            &b,
            "2-1-2.parquet",
            &[other.clone(), later.clone(), y.clone()],
        )
        .await;
        write(&b, "1-1-2.parquet", &[x.clone(), later.clone(), y.clone()]).await;
        // identical resends are one record, differing copies two
        let mut expect = vec![later, x, other, y];
        expect.sort_by_key(|r| std::cmp::Reverse(r.place()));
        for n in [1, 2, 1000] {
            assert_eq!(walk(&b, n).await, expect);
        }
        let rep = pass(&b, &cfg(), T + 3 * HOUR_NS).await.unwrap();
        assert_eq!((rep.compacted, rep.records), (1, 4));
        for n in [1, 2, 1000] {
            assert_eq!(walk(&b, n).await, expect);
        }
    }

    #[tokio::test]
    async fn a_copy_read_after_the_page_is_full_still_takes_its_place() {
        let tmp = tempfile::tempdir().unwrap();
        let b = crate::logstore::bucket::open(tmp.path().to_str().unwrap()).unwrap();
        let (x, other) = pair();
        let (low, high) = if x.place() < other.place() {
            (x, other)
        } else {
            (other, x)
        };
        let z = record(5, 20000, 200);
        // read first (its newest is z): the page of two is full with low
        write(&b, "1-1-2.parquet", &[low.clone(), z.clone()]).await;
        // then high, of the same time and id as the page's oldest
        write(&b, "2-1-2.parquet", std::slice::from_ref(&high)).await;
        let p = run(&b, &base(2)).await.unwrap();
        assert_eq!(p.records, vec![z.clone(), high.clone()]);
        assert_eq!(walk(&b, 1).await, vec![z, high.clone(), low.clone()]);

        // in one row group, low the last row of a batch read, high the
        // first of the next: the page of one is full with low by then
        let tmp = tempfile::tempdir().unwrap();
        let b = crate::logstore::bucket::open(tmp.path().to_str().unwrap()).unwrap();
        let mut rows: Vec<Record> = (0..8191).map(|i| record(i, i64::from(i), 200)).collect();
        rows.extend([low.clone(), high.clone()]);
        write(&b, "1-1-2.parquet", &rows).await;
        let p = run(&b, &base(1)).await.unwrap();
        assert_eq!(p.records, vec![high]);
        assert_eq!(p.scanned.rows, 8193);
    }

    #[tokio::test]
    async fn oldest_match_beyond_metadata_cache() {
        let tmp = tempfile::tempdir().unwrap();
        let b = crate::logstore::bucket::open(tmp.path().to_str().unwrap()).unwrap();
        let oldest = record(0, 1, 505);
        write(&b, "000-1-2.parquet", std::slice::from_ref(&oldest)).await;
        for i in 1..70u32 {
            write(
                &b,
                &format!("{i:03}-1-2.parquet"),
                &[record(i, i64::from(i) + 1, 200)],
            )
            .await;
        }
        let mut q = base(1);
        q.text = Some("/STATUS/505".into());
        let p = run(&b, &q).await.unwrap();
        assert_eq!(p.records, vec![oldest]);
        assert_eq!(
            (
                p.scanned.files,
                p.scanned.rows,
                p.scanned.row_groups_skipped
            ),
            (70, 70, 0)
        );
    }
}
