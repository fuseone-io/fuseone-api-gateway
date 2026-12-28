// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The log store's receiving end: batches of records the data planes send
//! (`POST /v1/ingest`), kept per environment by a writer on a thread of its
//! own. A batch is answered only once its records are synced to the
//! write-ahead log, so a data plane that got an answer can forget them; one
//! that got none sends them again, and the copies are dropped by id when
//! read and when compacted.
//!
//! Each environment has its own log under `{wal_dir}/{environment}`. Logs
//! left by an earlier run are opened at start, and what they kept is
//! uploaded as usual.

use std::collections::HashMap;
use std::path::PathBuf;
use std::sync::mpsc::{self, Receiver, RecvTimeoutError, SyncSender, TrySendError};
use std::sync::Mutex;
use std::time::{Duration, Instant};

use log::{error, info, warn};
use tokio::sync::oneshot;

use crate::logstore::bucket::Bucket;
use crate::logstore::layout;
use crate::logstore::record::Record;
use crate::logstore::writer::{self, Flushed, Rejected, Upload, Writer};
use crate::metrics::metrics;

/// Batches waiting for an environment's thread.
const QUEUE: usize = 256;
/// How long a thread waits for batches before looking at the clock.
const TICK: Duration = Duration::from_millis(200);
/// Records written between two syncs at most.
const GROUP: usize = 16_384;
/// Longest wait after a failed upload.
const MAX_BACKOFF: Duration = Duration::from_secs(60);

/// How the receiving end keeps what it gets.
#[derive(Clone, Debug)]
pub struct Config {
    /// One write-ahead log per environment under it.
    pub wal_dir: PathBuf,
    /// This process's name, kept in each file's metadata.
    pub instance: String,
    pub flush_interval: Duration,
    pub flush_bytes: u64,
    /// Pending bytes per environment past which batches are refused.
    pub max_pending_bytes: u64,
    /// Environments kept at most.
    pub max_environments: usize,
}

impl Config {
    pub fn new(wal_dir: impl Into<PathBuf>) -> Config {
        let w = writer::Config::new("");
        Config {
            wal_dir: wal_dir.into(),
            instance: String::new(),
            flush_interval: w.flush_interval,
            flush_bytes: w.flush_bytes,
            max_pending_bytes: w.max_pending_bytes,
            max_environments: 256,
        }
    }
}

/// Why a batch was not kept. The sender may try again later, except for
/// `Environment`.
#[derive(Debug, PartialEq)]
pub enum Refused {
    /// Not a valid environment name, or too many environments.
    Environment(String),
    /// Too much is waiting for the bucket already.
    Full,
    /// The batch is larger than all the log store may keep waiting: it
    /// never fits, the sender has to split it.
    TooLarge,
    /// The write-ahead log failed.
    Failed(String),
}

pub enum Msg {
    Batch(Vec<Record>, oneshot::Sender<Result<(), Refused>>),
    /// Flush what is pending and stop; answered when done.
    Stop(mpsc::Sender<()>),
}

/// The receiving end.
pub struct Ingest {
    config: Config,
    bucket: Bucket,
    writers: Mutex<HashMap<String, SyncSender<Msg>>>,
}

impl Ingest {
    /// Opens the logs an earlier run left, so what they kept is uploaded.
    pub fn open(config: Config, bucket: Bucket) -> Result<Ingest, String> {
        std::fs::create_dir_all(&config.wal_dir)
            .map_err(|e| format!("{}: {e}", config.wal_dir.display()))?;
        let ingest = Ingest {
            config,
            bucket,
            writers: Mutex::new(HashMap::new()),
        };
        let dir = std::fs::read_dir(&ingest.config.wal_dir)
            .map_err(|e| format!("{}: {e}", ingest.config.wal_dir.display()))?;
        for entry in dir.flatten() {
            let name = entry.file_name().to_string_lossy().to_string();
            if entry.path().is_dir() && layout::valid_environment(&name) {
                ingest.writer(&name)?;
            }
        }
        Ok(ingest)
    }

    /// The environment's thread, started on first use.
    fn writer(&self, environment: &str) -> Result<SyncSender<Msg>, String> {
        let mut writers = self.writers.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(tx) = writers.get(environment) {
            return Ok(tx.clone());
        }
        if writers.len() >= self.config.max_environments {
            return Err(format!(
                "more than {} environments",
                self.config.max_environments
            ));
        }
        let mut c = writer::Config::new(self.config.wal_dir.join(environment));
        c.environment = environment.to_string();
        c.writer = self.config.instance.clone();
        c.flush_interval = self.config.flush_interval;
        c.flush_bytes = self.config.flush_bytes;
        c.max_pending_bytes = self.config.max_pending_bytes;
        let w = Writer::open(c, self.bucket.clone())?;
        let (tx, rx) = mpsc::sync_channel(QUEUE);
        let env = environment.to_string();
        std::thread::Builder::new()
            .name(format!("logstore-{env}"))
            .spawn(move || run(&env, w, rx, TICK))
            .map_err(|e| format!("log store thread: {e}"))?;
        writers.insert(environment.to_string(), tx.clone());
        Ok(tx)
    }

    /// Keeps a batch: answered once it is synced to the write-ahead log.
    pub async fn accept(&self, environment: &str, records: Vec<Record>) -> Result<(), Refused> {
        if !layout::valid_environment(environment) {
            return Err(Refused::Environment(format!(
                "bad environment {environment:?}"
            )));
        }
        if records.is_empty() {
            return Ok(());
        }
        let n = records.len() as u64;
        let tx = self.writer(environment).map_err(|e| {
            if e.starts_with("more than") {
                Refused::Environment(e)
            } else {
                Refused::Failed(e)
            }
        })?;
        let (done, answer) = oneshot::channel();
        let result = match tx.try_send(Msg::Batch(records, done)) {
            Ok(()) => answer
                .await
                .unwrap_or_else(|_| Err(Refused::Failed("log store thread gone".into()))),
            Err(TrySendError::Full(_)) => Err(Refused::Full),
            Err(TrySendError::Disconnected(_)) => {
                Err(Refused::Failed("log store thread gone".into()))
            }
        };
        let label = if result.is_ok() {
            "accepted"
        } else {
            "refused"
        };
        metrics()
            .logstore_ingested
            .with_label_values(&[label])
            .inc_by(n);
        result
    }

    /// Flushes every environment and stops their threads, waiting at most
    /// `wait` in all.
    pub fn stop(&self, wait: Duration) {
        let deadline = Instant::now() + wait;
        let writers: Vec<_> = self
            .writers
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .drain()
            .collect();
        let mut answers = vec![];
        for (_, tx) in writers {
            let (done, rx) = mpsc::channel();
            if tx.send(Msg::Stop(done)).is_ok() {
                answers.push(rx);
            }
        }
        for rx in answers {
            let _ = rx.recv_timeout(deadline.saturating_duration_since(Instant::now()));
        }
    }
}

/// An environment's thread. Uploads run on a thread of their own, one at
/// a time, so batches keep being answered while the bucket is slow or down.
pub fn run(environment: &str, mut writer: Writer, rx: Receiver<Msg>, tick: Duration) {
    let (up_tx, up_rx) = mpsc::channel::<Upload>();
    let (done_tx, done_rx) = mpsc::channel::<(Upload, Result<Flushed, String>)>();
    let env = environment.to_string();
    let uploader = std::thread::Builder::new()
        .name(format!("logstore-up-{env}"))
        .spawn(move || {
            let rt = match tokio::runtime::Builder::new_current_thread()
                .enable_all()
                .build()
            {
                Ok(rt) => rt,
                Err(e) => return error!("log store {env}: runtime: {e}"),
            };
            for up in up_rx {
                let result = rt.block_on(up.run());
                if done_tx.send((up, result)).is_err() {
                    return;
                }
            }
        });
    if let Err(e) = uploader {
        return error!("log store {environment}: upload thread: {e}");
    }
    let m = metrics();
    let (pending, _) = writer.pending();
    m.logstore_pending.add(pending as i64);
    if pending > 0 {
        info!("log store {environment}: {pending} records recovered from the write-ahead log");
    }
    if writer.damaged > 0 {
        warn!(
            "log store {environment}: {} damaged regions in the write-ahead log skipped",
            writer.damaged
        );
    }
    let mut shown = pending as i64;
    let mut backoff = Duration::ZERO;
    let mut retry_at: Option<Instant> = None;
    let mut uploading = false;
    // Takes an upload's result.
    let finished = |writer: &mut Writer,
                    up: Upload,
                    result: Result<Flushed, String>,
                    backoff: &mut Duration,
                    retry: &mut Option<Instant>| {
        match &result {
            Ok(done) => {
                if done.files > 0 {
                    m.logstore_uploads.with_label_values(&["ok"]).inc();
                    m.logstore_upload_bytes.inc_by(done.bytes as u64);
                }
                *backoff = Duration::ZERO;
                *retry = None;
            }
            Err(e) => {
                m.logstore_uploads.with_label_values(&["error"]).inc();
                *backoff = (*backoff * 2).clamp(Duration::from_secs(1), MAX_BACKOFF);
                *retry = Some(Instant::now() + *backoff);
                error!(
                    "log store {environment}: {e}; retrying in {}s",
                    backoff.as_secs()
                );
            }
        }
        if let Err(e) = writer.finish(up, &result) {
            error!("log store {environment}: write-ahead log checkpoint: {e}");
        }
    };
    loop {
        let mut stop = None;
        let mut answers = vec![];
        let mut written = 0usize;
        match rx.recv_timeout(tick) {
            Ok(msg) => {
                let mut next = Some(msg);
                while let Some(msg) = next.take() {
                    match msg {
                        Msg::Batch(records, done) => {
                            let n = records.len();
                            let result = match writer.push_all(records) {
                                Ok(()) => {
                                    written += n;
                                    Ok(())
                                }
                                Err(Rejected::Full) => Err(Refused::Full),
                                Err(Rejected::TooLarge) => Err(Refused::TooLarge),
                                Err(Rejected::Wal(e)) => {
                                    error!("log store {environment}: write-ahead log: {e}");
                                    Err(Refused::Failed(e))
                                }
                            };
                            answers.push((done, result));
                        }
                        Msg::Stop(done) => {
                            stop = Some(done);
                            break;
                        }
                    }
                    if written < GROUP {
                        next = rx.try_recv().ok();
                    }
                }
            }
            Err(RecvTimeoutError::Timeout) => {}
            Err(RecvTimeoutError::Disconnected) => return,
        }
        if written > 0 {
            if let Err(e) = writer.sync() {
                error!("log store {environment}: write-ahead log sync: {e}");
                for (_, result) in answers.iter_mut() {
                    if result.is_ok() {
                        *result = Err(Refused::Failed(e.clone()));
                    }
                }
            }
        }
        for (done, result) in answers {
            let _ = done.send(result);
        }
        while let Ok((up, result)) = done_rx.try_recv() {
            uploading = false;
            finished(&mut writer, up, result, &mut backoff, &mut retry_at);
        }
        if let Some(done) = stop {
            // What is under way, then what is left: one more try each.
            if uploading {
                if let Ok((up, result)) = done_rx.recv() {
                    finished(&mut writer, up, result, &mut backoff, &mut retry_at);
                }
            }
            if let Ok(Some(up)) = writer.take() {
                if up_tx.send(up).is_ok() {
                    if let Ok((up, result)) = done_rx.recv() {
                        finished(&mut writer, up, result, &mut backoff, &mut retry_at);
                    }
                }
            }
            let now = writer.pending().0 as i64;
            m.logstore_pending.add(now - shown);
            let _ = done.send(());
            return;
        }
        if !uploading && writer.due() && retry_at.is_none_or(|t| Instant::now() >= t) {
            match writer.take() {
                Ok(Some(up)) => uploading = up_tx.send(up).is_ok(),
                Ok(None) => {}
                Err(e) => error!("log store {environment}: write-ahead log sync: {e}"),
            }
        }
        let now = writer.pending().0 as i64;
        m.logstore_pending.add(now - shown);
        shown = now;
    }
}

/// Flushes the log store when the server shuts down.
pub struct Shutdown(pub std::sync::Arc<Ingest>);

#[async_trait::async_trait]
impl pingora::services::background::BackgroundService for Shutdown {
    async fn start(&self, mut shutdown: pingora::server::ShutdownWatch) {
        let _ = shutdown.changed().await;
        let ingest = self.0.clone();
        let _ = tokio::task::spawn_blocking(move || ingest.stop(Duration::from_secs(30))).await;
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::logstore::bucket;
    use crate::logstore::parquet::tests::sample;
    use futures::TryStreamExt;
    use object_store::ObjectStoreExt;

    /// Records in the bucket's files under `logs/{env}/`.
    async fn uploaded(dir: &std::path::Path, env: &str) -> usize {
        let b = bucket::open(dir.to_str().unwrap()).unwrap();
        let prefix = object_store::path::Path::from(format!("logs/{env}"));
        let list: Vec<_> = b.store.list(Some(&prefix)).try_collect().await.unwrap();
        let mut n = 0;
        for meta in list {
            let bytes = b.store.get(&meta.location).await.unwrap().bytes().await;
            n += crate::logstore::parquet::decode(bytes.unwrap())
                .unwrap()
                .len();
        }
        n
    }

    /// The files of a test: on tmpfs where there is one. A batch is
    /// answered once the write-ahead log is synced to disk, and a disk
    /// busy writing (a build just ended) can take seconds for that.
    fn scratch_dir() -> tempfile::TempDir {
        tempfile::tempdir_in("/dev/shm")
            .or_else(|_| tempfile::tempdir())
            .unwrap()
    }

    fn config(dir: &std::path::Path) -> Config {
        let mut c = Config::new(dir.join("wal"));
        c.instance = "logs-0".into();
        c.flush_interval = Duration::from_secs(3600);
        c
    }

    fn open(dir: &std::path::Path, c: Config) -> Ingest {
        let b = bucket::open(dir.join("bucket").to_str().unwrap()).unwrap();
        Ingest::open(c, b).unwrap()
    }

    #[tokio::test]
    async fn batches_are_kept_per_environment_and_uploaded_on_stop() {
        let tmp = scratch_dir();
        let ingest = open(tmp.path(), config(tmp.path()));
        ingest
            .accept("prod", (0..3).map(sample).collect())
            .await
            .unwrap();
        ingest.accept("stage", vec![sample(9)]).await.unwrap();
        // Answered once synced: the log already holds them.
        assert!(tmp.path().join("wal/prod").is_dir());
        assert_eq!(uploaded(&tmp.path().join("bucket"), "prod").await, 0);
        ingest.stop(Duration::from_secs(10));
        assert_eq!(uploaded(&tmp.path().join("bucket"), "prod").await, 3);
        assert_eq!(uploaded(&tmp.path().join("bucket"), "stage").await, 1);
    }

    #[tokio::test]
    async fn a_restart_uploads_what_an_earlier_run_kept() {
        let tmp = scratch_dir();
        {
            let ingest = open(tmp.path(), config(tmp.path()));
            ingest
                .accept("prod", vec![sample(0), sample(1)])
                .await
                .unwrap();
            // A crash: never stopped, never flushed.
        }
        let mut c = config(tmp.path());
        c.flush_interval = Duration::from_millis(50);
        let _ingest = open(tmp.path(), c);
        let deadline = Instant::now() + Duration::from_secs(10);
        while uploaded(&tmp.path().join("bucket"), "prod").await < 2 {
            assert!(Instant::now() < deadline, "not uploaded after the restart");
            tokio::time::sleep(Duration::from_millis(50)).await;
        }
    }

    #[tokio::test]
    async fn bad_environments_and_full_logs_are_refused() {
        let tmp = scratch_dir();
        let mut c = config(tmp.path());
        c.max_environments = 1;
        c.max_pending_bytes = 2_000;
        let ingest = open(tmp.path(), c);
        for bad in ["", "../x", "a/b", "a.b", &"x".repeat(65)] {
            assert!(
                matches!(
                    ingest.accept(bad, vec![sample(0)]).await,
                    Err(Refused::Environment(_))
                ),
                "{bad:?}"
            );
        }
        ingest.accept("prod", vec![sample(0)]).await.unwrap();
        assert!(matches!(
            ingest.accept("stage", vec![sample(0)]).await,
            Err(Refused::Environment(_))
        ));
        let many: Vec<Record> = (0..100).map(sample).collect();
        assert_eq!(ingest.accept("prod", many).await, Err(Refused::TooLarge));
        let mut full = Ok(());
        for i in 1..100 {
            full = ingest.accept("prod", vec![sample(i)]).await;
            if full.is_err() {
                break;
            }
        }
        assert_eq!(full, Err(Refused::Full));
        assert_eq!(ingest.accept("prod", vec![]).await, Ok(()));
    }

    /// A bucket whose writes wait until it is opened: an upload that hangs
    /// for as long as the test wants. Counts the writes waiting.
    struct Gate {
        inner: object_store::local::LocalFileSystem,
        open: tokio::sync::watch::Sender<bool>,
        waiting: std::sync::atomic::AtomicUsize,
    }

    impl Gate {
        async fn pass(&self) {
            use std::sync::atomic::Ordering::SeqCst;
            self.waiting.fetch_add(1, SeqCst);
            let mut open = self.open.subscribe();
            let _ = open.wait_for(|o| *o).await;
            self.waiting.fetch_sub(1, SeqCst);
        }

        fn waiting(&self) -> usize {
            self.waiting.load(std::sync::atomic::Ordering::SeqCst)
        }
    }

    impl std::fmt::Debug for Gate {
        fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
            write!(f, "Gate")
        }
    }

    impl std::fmt::Display for Gate {
        fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
            write!(f, "Gate")
        }
    }

    #[async_trait::async_trait]
    impl object_store::ObjectStore for Gate {
        async fn put_opts(
            &self,
            location: &object_store::path::Path,
            payload: object_store::PutPayload,
            opts: object_store::PutOptions,
        ) -> object_store::Result<object_store::PutResult> {
            self.pass().await;
            self.inner.put_opts(location, payload, opts).await
        }
        async fn put_multipart_opts(
            &self,
            location: &object_store::path::Path,
            opts: object_store::PutMultipartOptions,
        ) -> object_store::Result<Box<dyn object_store::MultipartUpload>> {
            self.pass().await;
            self.inner.put_multipart_opts(location, opts).await
        }
        async fn get_opts(
            &self,
            location: &object_store::path::Path,
            options: object_store::GetOptions,
        ) -> object_store::Result<object_store::GetResult> {
            self.inner.get_opts(location, options).await
        }
        fn delete_stream(
            &self,
            locations: futures::stream::BoxStream<
                'static,
                object_store::Result<object_store::path::Path>,
            >,
        ) -> futures::stream::BoxStream<'static, object_store::Result<object_store::path::Path>>
        {
            self.inner.delete_stream(locations)
        }
        fn list(
            &self,
            prefix: Option<&object_store::path::Path>,
        ) -> futures::stream::BoxStream<'static, object_store::Result<object_store::ObjectMeta>>
        {
            self.inner.list(prefix)
        }
        async fn list_with_delimiter(
            &self,
            prefix: Option<&object_store::path::Path>,
        ) -> object_store::Result<object_store::ListResult> {
            self.inner.list_with_delimiter(prefix).await
        }
        async fn copy_opts(
            &self,
            from: &object_store::path::Path,
            to: &object_store::path::Path,
            options: object_store::CopyOptions,
        ) -> object_store::Result<()> {
            self.inner.copy_opts(from, to, options).await
        }
    }

    // The upload of the first batch hangs until the test lets it go: the
    // second batch is answered meanwhile, with nothing uploaded yet. The
    // deadlines only keep a broken build from hanging the suite.
    #[tokio::test]
    async fn batches_are_answered_while_an_upload_hangs() {
        let tmp = scratch_dir();
        let dir = tmp.path().join("bucket");
        std::fs::create_dir_all(&dir).unwrap();
        let gate = std::sync::Arc::new(Gate {
            inner: object_store::local::LocalFileSystem::new_with_prefix(&dir).unwrap(),
            open: tokio::sync::watch::Sender::new(false),
            waiting: Default::default(),
        });
        let bucket = Bucket {
            store: gate.clone(),
            prefix: object_store::path::Path::from(""),
            url: "gate".into(),
        };
        let mut c = config(tmp.path());
        c.flush_interval = Duration::from_millis(50);
        let ingest = Ingest::open(c, bucket).unwrap();
        ingest.accept("prod", vec![sample(0)]).await.unwrap();
        let deadline = Instant::now() + Duration::from_secs(30);
        while gate.waiting() == 0 {
            assert!(Instant::now() < deadline, "the first batch is not uploaded");
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
        let second = ingest.accept("prod", vec![sample(1)]);
        tokio::time::timeout(Duration::from_secs(30), second)
            .await
            .expect("the hung upload held the second batch")
            .unwrap();
        assert_eq!(gate.waiting(), 1, "the upload is still held");
        assert_eq!(uploaded(&dir, "prod").await, 0);
        gate.open.send_replace(true);
        ingest.stop(Duration::from_secs(20));
        assert_eq!(uploaded(&dir, "prod").await, 2);
    }
}
