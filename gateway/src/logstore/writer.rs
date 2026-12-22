//! The writer: records go to the write-ahead log first, then, every flush
//! interval (or once enough bytes are pending), into one Parquet file per UTC
//! hour, uploaded to the bucket. Only after every file of a flush is uploaded
//! does the log's checkpoint move past those records.
//!
//! File names are deterministic: the log's instance id and the position of
//! the first record not yet uploaded. A flush that fails, or a crash between
//! an upload and the checkpoint, uploads the same names again with the same
//! records (and maybe more), so a record never appears in two files.

use std::time::{Duration, Instant};

use object_store::path::Path;
use object_store::{ObjectStoreExt, PutPayload};

use crate::logstore::bucket::Bucket;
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
    /// This data plane's name, kept in each file's metadata.
    pub data_plane: String,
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
            data_plane: String::new(),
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
    rows: Vec<Record>,
    pending: u64,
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
            pending,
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
        let at = self
            .wal
            .append(&json)
            .map_err(|e| Rejected::Wal(e.to_string()))?;
        self.first.get_or_insert(at);
        self.since.get_or_insert_with(Instant::now);
        self.pending += json.len() as u64;
        self.rows.push(record.clone());
        Ok(())
    }

    /// Makes every record pushed so far durable.
    pub fn sync(&mut self) -> Result<(), String> {
        self.wal.sync().map_err(|e| e.to_string())
    }

    /// Records waiting for upload, and their size as JSON.
    pub fn pending(&self) -> (usize, u64) {
        (self.rows.len(), self.pending)
    }

    /// Whether a flush is due.
    pub fn due(&self) -> bool {
        self.pending >= self.config.flush_bytes
            || self
                .since
                .is_some_and(|t| t.elapsed() >= self.config.flush_interval)
    }

    /// Uploads every pending record, one file per hour, then moves the
    /// checkpoint. On error nothing is forgotten: the next flush tries again.
    pub async fn flush(&mut self) -> Result<Flushed, String> {
        let Some(first) = self.first else {
            return Ok(Flushed::default());
        };
        self.sync()?;
        let end = self.wal.position();
        let mut hours: std::collections::BTreeMap<i64, Vec<Record>> = Default::default();
        for r in &self.rows {
            hours
                .entry(r.time_ns.div_euclid(HOUR_NS))
                .or_default()
                .push(r.clone());
        }
        let mut done = Flushed::default();
        for (hour, rows) in hours {
            let metadata = vec![
                (
                    "fuseone.environment".into(),
                    self.config.environment.clone(),
                ),
                ("fuseone.data_plane".into(), self.config.data_plane.clone()),
                ("fuseone.instance".into(), self.instance.clone()),
                (
                    "fuseone.wal_range".into(),
                    format!(
                        "{}:{}-{}:{}",
                        first.segment, first.offset, end.segment, end.offset
                    ),
                ),
            ];
            let bytes = parquet::encode(&rows, metadata)?;
            let path = self.path(hour, first);
            done.bytes += bytes.len();
            self.bucket
                .store
                .put(&path, PutPayload::from(bytes))
                .await
                .map_err(|e| format!("upload {path}: {e}"))?;
            done.files += 1;
            done.records += rows.len();
        }
        self.wal.checkpoint(end).map_err(|e| e.to_string())?;
        self.rows.clear();
        self.pending = 0;
        self.first = None;
        self.since = None;
        Ok(done)
    }

    /// `{prefix}/logs/{env}/{yyyy}/{mm}/{dd}/{hh}/{instance}-{segment}-{offset}.parquet`
    fn path(&self, hour: i64, first: Position) -> Path {
        let (y, m, d) = civil(hour.div_euclid(24));
        let h = hour.rem_euclid(24);
        let name = format!(
            "logs/{}/{y:04}/{m:02}/{d:02}/{h:02}/{}-{:020}-{:016}.parquet",
            self.config.environment, self.instance, first.segment, first.offset
        );
        let mut path = self.bucket.prefix.clone();
        for part in name.split('/') {
            path = path.join(part);
        }
        path
    }
}

const HOUR_NS: i64 = 3_600_000_000_000;

/// Days since 1970-01-01 to (year, month, day), proleptic Gregorian.
fn civil(days: i64) -> (i64, u32, u32) {
    let z = days + 719_468;
    let era = z.div_euclid(146_097);
    let doe = z.rem_euclid(146_097);
    let yoe = (doe - doe / 1460 + doe / 36_524 - doe / 146_096) / 365;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let d = (doy - (153 * mp + 2) / 5 + 1) as u32;
    let m = if mp < 10 { mp + 3 } else { mp - 9 } as u32;
    let y = yoe + era * 400 + i64::from(m <= 2);
    (y, m, d)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::logstore::bucket;
    use crate::logstore::parquet::tests::sample;
    use futures::TryStreamExt;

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

    #[test]
    fn days_become_dates() {
        assert_eq!(civil(0), (1970, 1, 1));
        assert_eq!(civil(T0 / HOUR_NS / 24), (2026, 12, 22));
        assert_eq!(civil(-1), (1969, 12, 31));
        assert_eq!(civil(11_016), (2000, 2, 29));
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
        assert_eq!(
            got[0].0,
            format!(
                "logs/prod/2026/12/22/10/{}-{:020}-{:016}.parquet",
                w.instance, first.segment, first.offset
            )
        );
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

    #[tokio::test]
    async fn a_crash_after_upload_uploads_the_same_file_again() {
        let tmp = tempfile::tempdir().unwrap();
        let (wal, out) = (tmp.path().join("wal"), tmp.path().join("bucket"));
        let mut w = writer(&wal, &out);
        w.push(&at(0, T0)).unwrap();
        w.sync().unwrap();
        // Uploaded, but the process dies before the checkpoint.
        let first = w.first.unwrap();
        let path = w.path(T0 / HOUR_NS, first);
        let bytes = parquet::encode(&w.rows, vec![]).unwrap();
        w.bucket.store.put(&path, bytes.into()).await.unwrap();
        drop(w);

        let mut w = writer(&wal, &out);
        w.push(&at(1, T0 + 1)).unwrap();
        w.flush().await.unwrap();
        let got = files(&out).await;
        assert_eq!(got.len(), 1, "{got:?}");
        assert_eq!(got[0].0, path.to_string());
        assert_eq!(got[0].1.len(), 2);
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
