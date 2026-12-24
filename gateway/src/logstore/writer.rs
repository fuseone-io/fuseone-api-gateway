// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The writer, one per environment in the log store (`ingest`): records go
//! to the write-ahead log first, then, every flush
//! interval (or once enough bytes are pending), into one Parquet file per UTC
//! hour, uploaded to the bucket. Only after every file of a flush is uploaded
//! does the log's checkpoint move past those records.
//!
//! File names are deterministic: the log's instance id and the positions of
//! the first record of the upload and of the end of the log it covers. A
//! flush that fails, or a crash between an upload and the checkpoint,
//! uploads its records again: under the same name when they are the same,
//! under a new one when more came (copies that are the same are one record
//! when read and when compacted). A name never holds two different sets of records, so
//! the compactor, which deletes the files it replaced by name, cannot take
//! records it never merged with them.

use std::time::{Duration, Instant};

use object_store::buffered::BufWriter;
use object_store::path::Path;

use crate::logstore::bucket::Bucket;
use crate::logstore::layout::{self, HOUR_NS};
use crate::logstore::parquet;
use crate::logstore::record::Record;
use crate::logstore::wal::{Event, Position, Wal, WalConfig};

/// How a writer behaves.
#[derive(Clone, Debug)]
pub struct Config {
    /// The write-ahead log's directory.
    pub wal_dir: std::path::PathBuf,
    /// The environment the files are filed under.
    pub environment: String,
    /// The log store process's name, kept in each file's metadata.
    pub writer: String,
    /// Longest a record waits before its file is uploaded.
    pub flush_interval: Duration,
    /// Pending bytes (as JSON) that trigger a flush before the interval.
    pub flush_bytes: u64,
    /// Pending bytes past which new records are dropped (the bucket is down).
    pub max_pending_bytes: u64,
}

impl Config {
    pub fn new(wal_dir: impl Into<std::path::PathBuf>) -> Config {
        Config {
            wal_dir: wal_dir.into(),
            environment: "default".into(),
            writer: String::new(),
            flush_interval: Duration::from_secs(60),
            flush_bytes: 64 << 20,
            max_pending_bytes: 1 << 30,
        }
    }
}

/// Why a record was not kept.
#[derive(Debug, PartialEq)]
pub enum Rejected {
    /// Too much is pending upload already.
    Full,
    /// The batch is larger than all the log store may keep pending.
    TooLarge,
    /// The log could not write it.
    Wal(String),
}

/// What a flush did.
#[derive(Debug, Default, PartialEq)]
pub struct Flushed {
    pub files: usize,
    pub records: usize,
    pub bytes: usize,
}

pub struct Writer {
    config: Config,
    wal: Wal,
    bucket: Bucket,
    instance: String,
    /// Records not yet handed to an upload.
    rows: Vec<Record>,
    /// Their size as JSON.
    fresh: u64,
    /// The size of every record not yet uploaded, in an upload or not.
    pending: u64,
    /// Records in the upload under way, if any.
    in_flight: Option<usize>,
    first: Option<Position>,
    since: Option<Instant>,
    /// Damaged log regions found at open (crash leftovers).
    pub damaged: usize,
}

impl Writer {
    /// Opens the log and takes back every record not yet uploaded.
    pub fn open(config: Config, bucket: Bucket) -> Result<Writer, String> {
        let mut wal = Wal::open(WalConfig::new(&config.wal_dir))
            .map_err(|e| format!("log store wal {}: {e}", config.wal_dir.display()))?;
        let mut rows = Vec::new();
        let mut pending = 0;
        let mut first = None;
        let mut damaged = 0;
        for event in wal.replay().map_err(|e| e.to_string())? {
            match event {
                Event::Record(entry) => {
                    if let Ok(r) = serde_json::from_slice::<Record>(&entry.payload) {
                        first.get_or_insert(entry.position);
                        pending += entry.payload.len() as u64;
                        rows.push(r);
                    }
                }
                Event::Damaged { .. } => damaged += 1,
            }
        }
        let since = (!rows.is_empty()).then(Instant::now);
        Ok(Writer {
            instance: wal.instance_id().simple().to_string(),
            config,
            wal,
            bucket,
            rows,
            fresh: pending,
            pending,
            in_flight: None,
            first,
            since,
            damaged,
        })
    }

    /// Writes a record to the log (not yet synced).
    pub fn push(&mut self, record: &Record) -> Result<(), Rejected> {
        let json = serde_json::to_vec(record).map_err(|e| Rejected::Wal(e.to_string()))?;
        if self.pending + json.len() as u64 > self.config.max_pending_bytes {
            return Err(Rejected::Full);
        }
        self.append(record.clone(), json)
    }

    fn append(&mut self, record: Record, json: Vec<u8>) -> Result<(), Rejected> {
        let at = self
            .wal
            .append(&json)
            .map_err(|e| Rejected::Wal(e.to_string()))?;
        self.first.get_or_insert(at);
        self.since.get_or_insert_with(Instant::now);
        self.pending += json.len() as u64;
        self.fresh += json.len() as u64;
        self.rows.push(record);
        Ok(())
    }

    /// Writes a batch to the log, whole or not at all. The records are kept
    /// as they come, not copied.
    pub fn push_all(&mut self, records: Vec<Record>) -> Result<(), Rejected> {
        let lines = records
            .iter()
            .map(serde_json::to_vec)
            .collect::<Result<Vec<_>, _>>()
            .map_err(|e| Rejected::Wal(e.to_string()))?;
        let size: u64 = lines.iter().map(|l| l.len() as u64).sum();
        if size > self.config.max_pending_bytes {
            return Err(Rejected::TooLarge);
        }
        if self.pending + size > self.config.max_pending_bytes {
            return Err(Rejected::Full);
        }
        for (record, json) in records.into_iter().zip(lines) {
            self.append(record, json)?;
        }
        Ok(())
    }

    /// Makes every record pushed so far durable.
    pub fn sync(&mut self) -> Result<(), String> {
        self.wal.sync().map_err(|e| e.to_string())
    }

    /// Records waiting for upload (an upload under way included), and
    /// their size as JSON.
    pub fn pending(&self) -> (usize, u64) {
        (self.rows.len() + self.in_flight.unwrap_or(0), self.pending)
    }

    /// Whether a flush is due (never while an upload is under way).
    pub fn due(&self) -> bool {
        self.in_flight.is_none() && self.due_fresh()
    }

    fn due_fresh(&self) -> bool {
        self.fresh >= self.config.flush_bytes
            || self
                .since
                .is_some_and(|t| t.elapsed() >= self.config.flush_interval)
    }

    /// Uploads every pending record, one file per hour, then moves the
    /// checkpoint. On error nothing is forgotten: the next flush tries again.
    pub async fn flush(&mut self) -> Result<Flushed, String> {
        let Some(up) = self.take()? else {
            return Ok(Flushed::default());
        };
        let result = up.run().await;
        self.finish(up, &result)?;
        result
    }

    /// Hands every pending record to an upload, which can run elsewhere
    /// while new records keep coming: `None` if there is nothing to upload
    /// or an upload is under way. Its result goes back to `finish`.
    pub fn take(&mut self) -> Result<Option<Upload>, String> {
        if self.in_flight.is_some() {
            return Ok(None);
        }
        let Some(first) = self.first else {
            return Ok(None);
        };
        self.sync()?;
        let up = Upload {
            rows: std::mem::take(&mut self.rows),
            first,
            end: self.wal.position(),
            bytes: std::mem::take(&mut self.fresh),
            bucket: self.bucket.clone(),
            environment: self.config.environment.clone(),
            writer: self.config.writer.clone(),
            instance: self.instance.clone(),
        };
        self.in_flight = Some(up.rows.len());
        self.first = None;
        self.since = None;
        Ok(Some(up))
    }

    /// Takes an upload's result: on success the checkpoint moves past its
    /// records; on failure they are pending again, ahead of what came since,
    /// and the next upload uses the same file names.
    pub fn finish(&mut self, up: Upload, result: &Result<Flushed, String>) -> Result<(), String> {
        self.in_flight = None;
        match result {
            Ok(_) => {
                self.pending -= up.bytes;
                self.wal.checkpoint(up.end).map_err(|e| e.to_string())
            }
            Err(_) => {
                let mut rows = up.rows;
                rows.append(&mut self.rows);
                self.rows = rows;
                self.fresh += up.bytes;
                self.first = Some(up.first);
                self.since.get_or_insert_with(Instant::now);
                Ok(())
            }
        }
    }
}

/// Records handed to an upload: one Parquet file per hour.
pub struct Upload {
    rows: Vec<Record>,
    first: Position,
    end: Position,
    bytes: u64,
    bucket: Bucket,
    environment: String,
    writer: String,
    instance: String,
}

impl Upload {
    /// Writes and uploads the files. The records are not copied: they are
    /// sorted by reference, and each hour's file is encoded a block at a
    /// time and sent to the bucket as it is written.
    pub async fn run(&self) -> Result<Flushed, String> {
        let (first, end) = (self.first, self.end);
        let mut sorted: Vec<&Record> = self.rows.iter().collect();
        sorted.sort_by_key(|r| (r.time_ns, r.id));
        let hour_of = |r: &Record| r.time_ns.div_euclid(HOUR_NS);
        let mut done = Flushed::default();
        for rows in sorted.chunk_by(|a, b| hour_of(a) == hour_of(b)) {
            let hour = hour_of(rows[0]);
            let metadata = vec![
                ("fuseone.environment".into(), self.environment.clone()),
                ("fuseone.writer".into(), self.writer.clone()),
                ("fuseone.instance".into(), self.instance.clone()),
                (
                    "fuseone.wal_range".into(),
                    format!(
                        "{}:{}-{}:{}",
                        first.segment, first.offset, end.segment, end.offset
                    ),
                ),
            ];
            let path = self.path(hour);
            let fail = |e: &dyn std::fmt::Display| format!("upload {path}: {e}");
            let mut w = ::parquet::arrow::AsyncArrowWriter::try_new(
                BufWriter::new(self.bucket.store.clone(), path.clone()),
                parquet::schema(),
                Some(parquet::properties(metadata)),
            )
            .map_err(|e| fail(&e))?;
            let written = match parquet::write_sorted(&mut w, rows).await {
                Ok(()) => w.finish().await.map_err(|e| e.to_string()),
                Err(e) => Err(e),
            };
            if let Err(e) = written {
                // a file past the buffer was going up in parts: drop them
                if let Err(cleanup) = w.into_inner().abort().await {
                    return Err(format!(
                        "upload {path}: {e}; aborting its parts failed too, they may \
                         remain in the bucket: {cleanup}"
                    ));
                }
                return Err(fail(&e));
            }
            done.bytes += w.bytes_written();
            done.files += 1;
            done.records += rows.len();
        }
        Ok(done)
    }

    /// `{prefix}/logs/{env}/{yyyy}/{mm}/{dd}/{hh}/{instance}-{segment}-{offset}-{end segment}-{end offset}.parquet`
    fn path(&self, hour: i64) -> Path {
        layout::hour(&self.bucket.prefix, &self.environment, hour).join(
            format!(
                "{}-{:020}-{:016}-{:020}-{:016}.parquet",
                self.instance,
                self.first.segment,
                self.first.offset,
                self.end.segment,
                self.end.offset
            )
            .as_str(),
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::logstore::bucket;
    use crate::logstore::parquet::tests::sample;
    use futures::TryStreamExt;
    use object_store::ObjectStoreExt;

    // 2026-12-22T10:00:00Z
    const T0: i64 = 1_797_933_600 * 1_000_000_000;

    fn at(i: usize, ns: i64) -> Record {
        Record {
            time_ns: ns,
            id: ((ns as u128) << 16) | i as u128,
            ..sample(i as i64)
        }
    }

    async fn files(dir: &std::path::Path) -> Vec<(String, Vec<Record>)> {
        let b = bucket::open(dir.to_str().unwrap()).unwrap();
        let mut list: Vec<_> = b.store.list(None).try_collect().await.unwrap();
        list.retain(|m| m.location.extension() == Some("parquet"));
        list.sort_by(|a, b| a.location.cmp(&b.location));
        let mut out = vec![];
        for meta in list {
            let bytes = b.store.get(&meta.location).await.unwrap().bytes().await;
            out.push((
                meta.location.to_string(),
                parquet::decode(bytes.unwrap()).unwrap(),
            ));
        }
        out
    }

    fn writer(wal: &std::path::Path, bucket_dir: &std::path::Path) -> Writer {
        let mut c = Config::new(wal);
        c.environment = "prod".into();
        Writer::open(c, bucket::open(bucket_dir.to_str().unwrap()).unwrap()).unwrap()
    }

    #[tokio::test]
    async fn a_flush_files_records_by_hour() {
        let tmp = tempfile::tempdir().unwrap();
        let (wal, out) = (tmp.path().join("wal"), tmp.path().join("bucket"));
        let mut w = writer(&wal, &out);
        assert!(!w.due());
        let recs = [at(0, T0 + 5), at(1, T0 + HOUR_NS + 1), at(2, T0 + 1)];
        for r in &recs {
            w.push(r).unwrap();
        }
        assert_eq!(w.pending().0, 3);
        let first = w.first.unwrap();
        let done = w.flush().await.unwrap();
        assert_eq!((done.files, done.records), (2, 3));
        assert_eq!(w.pending(), (0, 0));

        let got = files(&out).await;
        // ...-{first}-{end}.parquet
        let from = format!(
            "logs/prod/2026/12/22/10/{}-{:020}-{:016}-",
            w.instance, first.segment, first.offset
        );
        assert!(got[0].0.starts_with(&from), "{}", got[0].0);
        assert_eq!(got[0].0.trim_start_matches(&from).len(), 20 + 1 + 16 + 8);
        assert!(got[1].0.starts_with("logs/prod/2026/12/22/11/"));
        assert_eq!(got[0].1, vec![recs[2].clone(), recs[0].clone()]);
        assert_eq!(got[1].1, vec![recs[1].clone()]);

        // Nothing left to replay, nothing left to flush.
        drop(w);
        let mut w = writer(&wal, &out);
        assert_eq!(w.pending().0, 0);
        assert_eq!(w.flush().await.unwrap(), Flushed::default());
    }

    #[tokio::test]
    async fn records_synced_before_a_crash_are_uploaded_once() {
        let tmp = tempfile::tempdir().unwrap();
        let (wal, out) = (tmp.path().join("wal"), tmp.path().join("bucket"));
        let mut w = writer(&wal, &out);
        w.push(&at(0, T0)).unwrap();
        w.flush().await.unwrap();
        w.push(&at(1, T0 + 1)).unwrap();
        w.push(&at(2, T0 + 2)).unwrap();
        w.sync().unwrap();
        drop(w); // crash: never flushed

        let mut w = writer(&wal, &out);
        assert_eq!(w.pending().0, 2);
        assert!(w.since.is_some());
        w.push(&at(3, T0 + 3)).unwrap();
        w.flush().await.unwrap();

        let got = files(&out).await;
        let all: Vec<u128> = got
            .iter()
            .flat_map(|(_, r)| r.iter().map(|r| r.id))
            .collect();
        let mut want: Vec<u128> = (0..4).map(|i| at(i, T0 + i as i64).id).collect();
        let mut sorted = all.clone();
        sorted.sort();
        want.sort();
        assert_eq!(sorted, want);
        assert_eq!(got.len(), 2);
    }

    // A file sent again with more records gets a name of its own: the
    // compactor deletes the version it replaced by name, and must not take
    // the new one with it. The copies are dropped by id when read.
    #[tokio::test]
    async fn a_crash_after_upload_sends_the_records_again_under_a_new_name() {
        let tmp = tempfile::tempdir().unwrap();
        let (wal, out) = (tmp.path().join("wal"), tmp.path().join("bucket"));
        let mut w = writer(&wal, &out);
        w.push(&at(0, T0)).unwrap();
        // Uploaded, but the process dies before the checkpoint.
        let up = w.take().unwrap().unwrap();
        let path = up.path(T0 / HOUR_NS);
        up.run().await.unwrap();
        drop(w);

        let mut w = writer(&wal, &out);
        w.push(&at(1, T0 + 1)).unwrap();
        w.flush().await.unwrap();
        let got = files(&out).await;
        assert_eq!(got.len(), 2, "{got:?}");
        let first = got.iter().find(|(p, _)| *p == path.to_string()).unwrap();
        assert_eq!(first.1, vec![at(0, T0)]);
        let again = got.iter().find(|(p, _)| *p != path.to_string()).unwrap();
        assert_eq!(again.1, vec![at(0, T0), at(1, T0 + 1)]);
    }

    // The same records, sent again, keep their name.
    #[tokio::test]
    async fn a_failed_upload_sent_again_unchanged_keeps_its_name() {
        let tmp = tempfile::tempdir().unwrap();
        let (wal, out) = (tmp.path().join("wal"), tmp.path().join("bucket"));
        let mut w = writer(&wal, &out);
        w.push(&at(0, T0)).unwrap();
        let up = w.take().unwrap().unwrap();
        let path = up.path(T0 / HOUR_NS);
        w.finish(up, &Err("bucket down".into())).unwrap();
        let up = w.take().unwrap().unwrap();
        assert_eq!(up.path(T0 / HOUR_NS), path);
    }

    // A batch is taken whole or not at all, and one that can never fit is
    // told apart from a log store that is only full for now.
    #[tokio::test]
    async fn a_batch_is_taken_whole_or_not_at_all() {
        let tmp = tempfile::tempdir().unwrap();
        let (wal, out) = (tmp.path().join("wal"), tmp.path().join("bucket"));
        let mut c = Config::new(&wal);
        c.environment = "prod".into();
        let size = serde_json::to_vec(&at(0, T0)).unwrap().len() as u64;
        c.max_pending_bytes = size * 3;
        let mut w = Writer::open(c, bucket::open(out.to_str().unwrap()).unwrap()).unwrap();
        let batch = |n: usize, from: usize| {
            (from..from + n)
                .map(|i| at(i, T0 + i as i64))
                .collect::<Vec<_>>()
        };
        assert_eq!(w.push_all(batch(4, 0)), Err(Rejected::TooLarge));
        assert_eq!(w.pending().0, 0, "nothing of it taken");
        w.push_all(batch(2, 0)).unwrap();
        assert_eq!(w.push_all(batch(2, 2)), Err(Rejected::Full));
        assert_eq!(w.pending().0, 2, "the second batch left out whole");
    }

    #[tokio::test]
    async fn a_failed_upload_keeps_the_records() {
        let tmp = tempfile::tempdir().unwrap();
        let (wal, out) = (tmp.path().join("wal"), tmp.path().join("bucket"));
        let mut w = writer(&wal, &out);
        w.push(&at(0, T0)).unwrap();
        // The bucket goes away: its directory becomes a file.
        std::fs::remove_dir_all(&out).unwrap();
        std::fs::write(&out, b"x").unwrap();
        assert!(w.flush().await.unwrap_err().starts_with("upload logs/"));
        assert_eq!(w.pending().0, 1);

        std::fs::remove_file(&out).unwrap();
        std::fs::create_dir(&out).unwrap();
        w.push(&at(1, T0 + 1)).unwrap();
        assert_eq!(w.flush().await.unwrap().records, 2);
        assert_eq!(files(&out).await[0].1.len(), 2);
    }

    #[tokio::test]
    async fn records_keep_coming_while_an_upload_is_under_way() {
        let tmp = tempfile::tempdir().unwrap();
        let (wal, out) = (tmp.path().join("wal"), tmp.path().join("bucket"));
        let mut w = writer(&wal, &out);
        w.push(&at(0, T0)).unwrap();
        let up = w.take().unwrap().unwrap();
        assert!(w.take().unwrap().is_none(), "one upload at a time");
        w.push(&at(1, T0 + 1)).unwrap();
        assert_eq!(w.pending().0, 2);
        assert!(!w.due(), "nothing more is due while it runs");
        // It fails: its records are pending again, ahead of the new one.
        w.finish(up, &Err("bucket down".into())).unwrap();
        assert_eq!(w.pending().0, 2);
        let up = w.take().unwrap().unwrap();
        w.push(&at(2, T0 + 2)).unwrap();
        let done = up.run().await;
        assert_eq!(done.as_ref().unwrap().records, 2);
        w.finish(up, &done).unwrap();
        assert_eq!(w.pending().0, 1);
        assert_eq!(w.flush().await.unwrap().records, 1);
        let f = files(&out).await;
        assert_eq!(f.len(), 2);
        assert_eq!(f.iter().map(|(_, r)| r.len()).sum::<usize>(), 3);
        // Every record was uploaded: a restart has nothing to take back.
        drop(w);
        let w = writer(&wal, &out);
        assert_eq!(w.pending().0, 0);
    }

    #[tokio::test]
    async fn past_the_cap_records_are_dropped_and_flushes_come_early() {
        let tmp = tempfile::tempdir().unwrap();
        let mut c = Config::new(tmp.path().join("wal"));
        let size = serde_json::to_vec(&at(0, T0)).unwrap().len() as u64;
        c.flush_bytes = size * 2;
        c.max_pending_bytes = size * 3;
        let b = bucket::open(tmp.path().join("b").to_str().unwrap()).unwrap();
        let mut w = Writer::open(c, b).unwrap();
        w.push(&at(0, T0)).unwrap();
        assert!(!w.due());
        w.push(&at(0, T0)).unwrap();
        assert!(w.due());
        w.push(&at(0, T0)).unwrap();
        assert_eq!(w.push(&at(0, T0)), Err(Rejected::Full));
        assert_eq!(w.pending().0, 3);
    }

    /// After the bucket was down: two hours wait in the log, the log store
    /// starts again, the second hour's upload fails, then both go. Each file
    /// holds its hour's records once, sorted, in one row group, with its
    /// metadata; the first keeps its name and its bytes' records.
    #[tokio::test]
    async fn a_recovery_interrupted_at_its_second_file_uploads_both_whole() {
        use ::parquet::arrow::arrow_reader::ParquetRecordBatchReaderBuilder;
        let tmp = tempfile::tempdir().unwrap();
        let (wal, out) = (tmp.path().join("wal"), tmp.path().join("bucket"));
        // more rows an hour than the encoder takes at once
        let per_hour = 9_000;
        let mut recs: Vec<Record> = (0..2 * per_hour)
            .map(|i| at(i, T0 + (i % 2) as i64 * HOUR_NS + (i / 2) as i64 * 1_000))
            .collect();
        // pushed out of order: later first, hours interleaved
        recs.reverse();
        {
            let mut w = writer(&wal, &out);
            for r in &recs {
                w.push(r).unwrap();
            }
            w.sync().unwrap();
        }
        let mut w = writer(&wal, &out);
        assert_eq!(w.pending().0, recs.len());
        let first = w.first.unwrap();
        // the second hour's directory cannot be made
        let eleven = out.join("logs/prod/2026/12/22/11");
        std::fs::create_dir_all(eleven.parent().unwrap()).unwrap();
        std::fs::write(&eleven, b"x").unwrap();
        let e = w.flush().await.unwrap_err();
        assert!(e.starts_with("upload logs/prod/2026/12/22/11/"), "{e}");
        assert_eq!(w.pending().0, recs.len());
        let before = files(&out).await;
        assert_eq!(before.len(), 1);
        std::fs::remove_file(&eleven).unwrap();
        let done = w.flush().await.unwrap();
        assert_eq!((done.files, done.records), (2, recs.len()));
        let got = files(&out).await;
        assert_eq!(got.len(), 2);
        assert_eq!(got[0], before[0], "the first file sent again as it was");
        for (h, (path, rows)) in got.iter().enumerate() {
            let mut want: Vec<Record> = recs
                .iter()
                .filter(|r| r.time_ns.div_euclid(HOUR_NS) == T0 / HOUR_NS + h as i64)
                .cloned()
                .collect();
            want.sort_by_key(|r| (r.time_ns, r.id));
            assert_eq!(rows.len(), per_hour);
            assert_eq!(*rows, want, "{path}");
            let b = bucket::open(out.to_str().unwrap()).unwrap();
            let bytes = b
                .store
                .get(&Path::from(path.as_str()))
                .await
                .unwrap()
                .bytes()
                .await
                .unwrap();
            let r = ParquetRecordBatchReaderBuilder::try_new(bytes).unwrap();
            let md = r.metadata();
            assert_eq!(md.num_row_groups(), 1, "{path}");
            let kv: std::collections::HashMap<_, _> = md
                .file_metadata()
                .key_value_metadata()
                .unwrap()
                .iter()
                .map(|k| (k.key.as_str(), k.value.clone().unwrap_or_default()))
                .collect();
            assert_eq!(kv["fuseone.environment"], "prod");
            assert_eq!(kv["fuseone.instance"], w.instance);
            assert_eq!(kv["fuseone.signal"], "access_logs");
            assert!(
                kv["fuseone.wal_range"]
                    .starts_with(&format!("{}:{}-", first.segment, first.offset)),
                "{kv:?}"
            );
        }
        drop(w);
        assert_eq!(writer(&wal, &out).pending().0, 0);
    }

    #[tokio::test]
    async fn the_interval_makes_a_flush_due() {
        let tmp = tempfile::tempdir().unwrap();
        let mut c = Config::new(tmp.path().join("wal"));
        c.flush_interval = Duration::from_millis(20);
        let b = bucket::open(tmp.path().join("b").to_str().unwrap()).unwrap();
        let mut w = Writer::open(c, b).unwrap();
        tokio::time::sleep(Duration::from_millis(30)).await;
        assert!(!w.due(), "nothing pending");
        w.push(&at(0, T0)).unwrap();
        assert!(!w.due());
        tokio::time::sleep(Duration::from_millis(30)).await;
        assert!(w.due());
    }
}
