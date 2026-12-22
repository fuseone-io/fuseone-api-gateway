//! The process's log store: a queue the proxy hands records to without
//! waiting, and a thread of its own that writes them to the write-ahead log
//! (synced in groups) and flushes them to the bucket when due. Uploads never
//! hold up a request; while the bucket is down records pile up in the log,
//! up to the pending cap, and are uploaded once it is back.

use std::sync::mpsc::{self, Receiver, RecvTimeoutError, SyncSender, TrySendError};
use std::sync::OnceLock;
use std::time::{Duration, Instant};

use log::{error, info, warn};

use crate::logstore::record::Record;
use crate::logstore::writer::{Rejected, Writer};
use crate::metrics::metrics;

/// Records waiting for the log store's thread. Past it they are dropped.
const QUEUE: usize = 65_536;
/// How long the thread waits for records before looking at the clock.
const TICK: Duration = Duration::from_millis(200);
/// Records written between two syncs at most.
const GROUP: usize = 4096;
/// Longest wait after a failed upload.
const MAX_BACKOFF: Duration = Duration::from_secs(60);

pub enum Msg {
    Record(Box<Record>),
    /// Flush what is pending and stop; answered when done.
    Stop(mpsc::Sender<()>),
}

static SINK: OnceLock<SyncSender<Msg>> = OnceLock::new();

/// Whether this process keeps its access logs in a log store.
pub fn enabled() -> bool {
    SINK.get().is_some()
}

/// Hands a record to the log store, never waiting.
pub fn record(r: Record) {
    if let Some(tx) = SINK.get() {
        offer(tx, r);
    }
}

fn offer(tx: &SyncSender<Msg>, r: Record) {
    match tx.try_send(Msg::Record(Box::new(r))) {
        Ok(()) => {}
        Err(TrySendError::Full(_)) | Err(TrySendError::Disconnected(_)) => metrics()
            .logstore_records
            .with_label_values(&["dropped"])
            .inc(),
    }
}

/// Starts the log store's thread for this process.
pub fn start(writer: Writer) -> Result<(), String> {
    let (tx, rx) = mpsc::sync_channel(QUEUE);
    SINK.set(tx)
        .map_err(|_| "the log store is already started".to_string())?;
    spawn(writer, rx)?;
    Ok(())
}

/// Flushes what is pending and stops the thread, waiting at most `wait`.
pub fn stop(wait: Duration) {
    if let Some(tx) = SINK.get() {
        let (done, rx) = mpsc::channel();
        if tx.send(Msg::Stop(done)).is_ok() {
            let _ = rx.recv_timeout(wait);
        }
    }
}

fn spawn(writer: Writer, rx: Receiver<Msg>) -> Result<std::thread::JoinHandle<()>, String> {
    std::thread::Builder::new()
        .name("logstore".into())
        .spawn(move || run(writer, rx, TICK))
        .map_err(|e| format!("log store thread: {e}"))
}

/// The thread's loop.
pub fn run(mut writer: Writer, rx: Receiver<Msg>, tick: Duration) {
    let rt = match tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
    {
        Ok(rt) => rt,
        Err(e) => return error!("log store: runtime: {e}"),
    };
    let m = metrics();
    let (pending, _) = writer.pending();
    m.logstore_pending.set(pending as i64);
    if pending > 0 {
        info!("log store: {pending} records recovered from the write-ahead log");
    }
    if writer.damaged > 0 {
        warn!(
            "log store: {} damaged regions in the write-ahead log skipped",
            writer.damaged
        );
    }
    let mut backoff = Duration::ZERO;
    let mut retry_at: Option<Instant> = None;
    let flush = |writer: &mut Writer, backoff: &mut Duration, retry: &mut Option<Instant>| {
        match rt.block_on(writer.flush()) {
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
                error!("log store: {e}; retrying in {}s", backoff.as_secs());
            }
        }
        m.logstore_pending.set(writer.pending().0 as i64);
    };
    loop {
        let mut stop = None;
        let mut written = 0usize;
        match rx.recv_timeout(tick) {
            Ok(msg) => {
                let mut next = Some(msg);
                while let Some(msg) = next.take() {
                    match msg {
                        Msg::Record(r) => {
                            let result = match writer.push(&r) {
                                Ok(()) => "accepted",
                                Err(Rejected::Full) => "dropped",
                                Err(Rejected::Wal(e)) => {
                                    error!("log store: write-ahead log: {e}");
                                    "error"
                                }
                            };
                            m.logstore_records.with_label_values(&[result]).inc();
                            written += 1;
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
                error!("log store: write-ahead log sync: {e}");
            }
            m.logstore_pending.set(writer.pending().0 as i64);
        }
        if let Some(done) = stop {
            flush(&mut writer, &mut backoff, &mut retry_at);
            let _ = done.send(());
            return;
        }
        if writer.due() && retry_at.is_none_or(|t| Instant::now() >= t) {
            flush(&mut writer, &mut backoff, &mut retry_at);
        }
    }
}

/// Flushes the log store when the server shuts down.
pub struct Shutdown;

#[async_trait::async_trait]
impl pingora::services::background::BackgroundService for Shutdown {
    async fn start(&self, mut shutdown: pingora::server::ShutdownWatch) {
        let _ = shutdown.changed().await;
        let _ = tokio::task::spawn_blocking(|| stop(Duration::from_secs(30))).await;
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::logstore::bucket;
    use crate::logstore::parquet::tests::sample;
    use crate::logstore::writer::Config;
    use futures::TryStreamExt;
    use object_store::ObjectStoreExt;

    async fn uploaded(dir: &std::path::Path) -> usize {
        let b = bucket::open(dir.to_str().unwrap()).unwrap();
        let list: Vec<_> = b.store.list(None).try_collect().await.unwrap();
        let mut n = 0;
        for meta in list {
            let bytes = b.store.get(&meta.location).await.unwrap().bytes().await;
            n += crate::logstore::parquet::decode(bytes.unwrap())
                .unwrap()
                .len();
        }
        n
    }

    #[tokio::test]
    async fn records_reach_the_bucket_when_due_and_on_stop() {
        let tmp = tempfile::tempdir().unwrap();
        let out = tmp.path().join("bucket");
        let mut c = Config::new(tmp.path().join("wal"));
        c.flush_interval = Duration::from_millis(100);
        let w = Writer::open(c, bucket::open(out.to_str().unwrap()).unwrap()).unwrap();
        let (tx, rx) = mpsc::sync_channel(16);
        let thread = std::thread::spawn(move || run(w, rx, Duration::from_millis(10)));
        for i in 0..3 {
            offer(&tx, sample(i));
        }
        let deadline = Instant::now() + Duration::from_secs(5);
        while uploaded(&out).await < 3 {
            assert!(Instant::now() < deadline, "not flushed by the interval");
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
        offer(&tx, sample(3));
        let (done, wait) = mpsc::channel();
        tx.send(Msg::Stop(done)).unwrap();
        wait.recv_timeout(Duration::from_secs(5)).unwrap();
        thread.join().unwrap();
        assert_eq!(uploaded(&out).await, 4);
    }

    #[test]
    fn a_full_queue_drops_without_waiting() {
        let (tx, _rx) = mpsc::sync_channel(1);
        let before = metrics()
            .logstore_records
            .with_label_values(&["dropped"])
            .get();
        offer(&tx, sample(0));
        offer(&tx, sample(1));
        let after = metrics()
            .logstore_records
            .with_label_values(&["dropped"])
            .get();
        assert!(after > before);
    }
}
