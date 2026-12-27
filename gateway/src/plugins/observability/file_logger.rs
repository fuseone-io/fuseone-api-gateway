// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `file-logger`: appends one JSON line per request to a file, as APISIX
//! 3.21's file-logger does. Writes go through one thread per file, never on
//! the request path; a file moved away (log rotation) is opened again.

use super::logger::Logger;
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, RequestInfo, ResponseHeader,
};
use log::error;
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::Value;
use std::collections::HashMap;
use std::fs::{File, OpenOptions};
use std::io::Write;
use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::mpsc::{sync_channel, Receiver, RecvTimeoutError, SyncSender, TrySendError};
use std::sync::{Arc, LazyLock, Mutex};
use std::time::{Duration, Instant};

const NAME: &str = "file-logger";
/// How often a writer checks whether its file was moved away.
const ROTATION_CHECK: Duration = Duration::from_secs(1);

/// The configuration's JSON Schema: its own fields and the logger's.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::merged([
        crate::plugins::schema::of::<Conf>(),
        super::logger::schema(),
    ])
}

#[derive(Deserialize, JsonSchema)]
struct Conf {
    path: String,
    #[serde(rename = "match")]
    matches: Option<Vec<Value>>,
}

/// Lines waiting for a file's writer, as many as a batched logger keeps.
const MAX_QUEUED: usize = super::batch::MAX_PENDING;

/// The lines bound for one file. When the writer falls behind (a slow or
/// stuck disk), new lines are dropped rather than held in memory.
#[derive(Debug)]
pub(crate) struct Queue {
    tx: SyncSender<String>,
    dropped: AtomicU64,
    started: Instant,
    next_report_ms: AtomicU64,
}

impl Queue {
    fn new(tx: SyncSender<String>) -> Self {
        Queue {
            tx,
            dropped: AtomicU64::new(0),
            started: Instant::now(),
            next_report_ms: AtomicU64::new(0),
        }
    }

    // Use a monotonic deadline. A delayed caller cannot move it backwards.
    fn claim_report(&self, now_ms: u64) -> bool {
        let next = self.next_report_ms.load(Ordering::Relaxed);
        now_ms >= next
            && self
                .next_report_ms
                .compare_exchange(
                    next,
                    now_ms.saturating_add(1000),
                    Ordering::Relaxed,
                    Ordering::Relaxed,
                )
                .is_ok()
    }

    /// Queues a line; false when it was dropped.
    fn push(&self, line: String, path: &std::path::Path) -> bool {
        let gone = match self.tx.try_send(line) {
            Ok(()) => return true,
            Err(TrySendError::Full(_)) => false,
            Err(TrySendError::Disconnected(_)) => true,
        };
        self.dropped.fetch_add(1, Ordering::Relaxed);
        // once a second at most, with the count so far
        if self.claim_report(self.started.elapsed().as_millis() as u64) {
            let dropped = self.dropped.load(Ordering::Relaxed);
            if gone {
                error!(
                    "{NAME}: writer of {} is gone, {dropped} lines dropped",
                    path.display()
                );
            } else {
                error!(
                    "{NAME}: {} is not keeping up, {MAX_QUEUED} lines queued: {dropped} lines dropped",
                    path.display()
                );
            }
        }
        false
    }
}

/// The writer of each file, shared by every logger writing to it.
static WRITERS: LazyLock<Mutex<HashMap<PathBuf, Arc<Queue>>>> = LazyLock::new(Default::default);

// The registry owns one sender so reloads can reuse a writer while it drains.
// Retire it only when no logger owns it and all accepted lines are drained.
fn next_line(path: &std::path::Path, rx: &Receiver<String>) -> Option<String> {
    loop {
        match rx.recv_timeout(ROTATION_CHECK) {
            Ok(line) => return Some(line),
            Err(RecvTimeoutError::Disconnected) => return None,
            Err(RecvTimeoutError::Timeout) => {
                let mut writers = WRITERS.lock().unwrap_or_else(|e| e.into_inner());
                if Arc::strong_count(writers.get(path)?) == 1 {
                    // A final sender may have queued a line after the timeout.
                    // While we hold the registry lock no new logger can join.
                    if let Ok(line) = rx.try_recv() {
                        return Some(line);
                    }
                    writers.remove(path);
                    return None;
                }
            }
        }
    }
}

fn writer(path: PathBuf) -> Arc<Queue> {
    let mut writers = WRITERS.lock().unwrap_or_else(|e| e.into_inner());
    writers
        .entry(path.clone())
        .or_insert_with(|| {
            let (tx, rx) = sync_channel::<String>(MAX_QUEUED);
            std::thread::Builder::new()
                .name("file-logger".into())
                .spawn(move || {
                    let mut file: Option<(File, u64)> = None;
                    let mut checked = Instant::now();
                    while let Some(line) = next_line(&path, &rx) {
                        if file.is_some() && checked.elapsed() >= ROTATION_CHECK {
                            checked = Instant::now();
                            let current = file.as_ref().map(|(_, ino)| *ino);
                            if inode(&path) != current {
                                file = None;
                            }
                        }
                        if file.is_none() {
                            match OpenOptions::new().create(true).append(true).open(&path) {
                                Ok(f) => file = Some((f, inode(&path).unwrap_or(0))),
                                Err(e) => {
                                    error!(
                                        "failed to open file: {}, error info: {e}",
                                        path.display()
                                    );
                                    continue;
                                }
                            }
                        }
                        if let Some((f, _)) = file.as_mut() {
                            if let Err(e) = f.write_all(line.as_bytes()) {
                                error!("failed to write file: {}, error info: {e}", path.display());
                                file = None;
                            }
                        }
                    }
                })
                .expect("file-logger thread");
            Arc::new(Queue::new(tx))
        })
        .clone()
}

#[cfg(unix)]
fn inode(path: &PathBuf) -> Option<u64> {
    use std::os::unix::fs::MetadataExt;
    std::fs::metadata(path).ok().map(|m| m.ino())
}

#[cfg(not(unix))]
fn inode(path: &PathBuf) -> Option<u64> {
    std::fs::metadata(path).ok().map(|_| 0)
}

#[derive(Debug)]
pub struct FileLogger {
    logger: Logger,
    path: PathBuf,
    writer: Arc<Queue>,
}

impl FileLogger {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        if c.matches.as_ref().is_some_and(|m| m.len() > 20) {
            return Err(invalid(NAME, "match holds at most 20 expressions"));
        }
        if c.path.is_empty() {
            return Err(invalid(NAME, "path must not be empty"));
        }
        let path = PathBuf::from(c.path);
        Ok(FileLogger {
            logger: Logger::from_conf(NAME, conf)?,
            writer: writer(path.clone()),
            path,
        })
    }
}

impl Plugin for FileLogger {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        399
    }
    fn access(&self, req: &RequestInfo, ctx: &mut PluginCtx, _: &Consumers) -> Outcome {
        self.logger.access(req, ctx);
        Outcome::Continue
    }
    fn on_response(&self) -> bool {
        true
    }
    fn header_filter(
        &self,
        req: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) -> Option<usize> {
        self.logger.header_filter(req, resp, ctx);
        None
    }
    fn log(&self, req: &RequestInfo, ctx: &mut PluginCtx) {
        if let Some(entry) = self.logger.entry(req, ctx) {
            self.writer.push(format!("{entry}\n"), &self.path);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::Req;
    use serde_json::json;

    fn wait_lines(path: &std::path::Path, n: usize) -> Vec<Value> {
        for _ in 0..200 {
            if let Ok(text) = std::fs::read_to_string(path) {
                let lines: Vec<Value> = text
                    .lines()
                    .map(|l| serde_json::from_str(l).unwrap())
                    .collect();
                if lines.len() >= n {
                    return lines;
                }
            }
            std::thread::sleep(Duration::from_millis(10));
        }
        panic!("{} lines not written to {}", n, path.display());
    }

    #[test]
    fn appends_one_json_line_per_request_and_follows_rotation() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("access.log");
        let p = FileLogger::from_conf(&json!({"path": path, "log_format": {"u": "$uri"}})).unwrap();
        let mut ctx = PluginCtx::default();
        p.log(&Req::get("/a").info(), &mut ctx);
        p.log(&Req::get("/b").info(), &mut ctx);
        let lines = wait_lines(&path, 2);
        assert_eq!(lines[0], json!({"u": "/a", "route_id": "r1"}));
        assert_eq!(lines[1]["u"], "/b");

        // rotated away: the next lines go to a new file
        std::fs::rename(&path, dir.path().join("access.log.1")).unwrap();
        std::thread::sleep(ROTATION_CHECK + Duration::from_millis(50));
        p.log(&Req::get("/c").info(), &mut ctx);
        assert_eq!(wait_lines(&path, 1)[0]["u"], "/c");
    }

    #[test]
    fn match_leaves_requests_out() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("m.log");
        let p = FileLogger::from_conf(&json!({"path": path, "log_format": {"u": "$uri"},
            "match": [[["arg_log", "==", "1"]]]}))
        .unwrap();
        let mut ctx = PluginCtx::default();
        p.log(&Req::get("/no").info(), &mut ctx);
        p.log(&Req::get("/yes?log=1").info(), &mut ctx);
        let lines = wait_lines(&path, 1);
        assert_eq!(lines.len(), 1);
        assert_eq!(lines[0]["u"], "/yes");
    }

    #[test]
    fn lines_beyond_the_queue_are_dropped_and_counted() {
        // a writer that does not keep up: nobody reads the channel
        let (tx, rx) = sync_channel(2);
        let q = Queue::new(tx);
        let path = std::path::Path::new("/slow/disk.log");
        assert!(q.push("1\n".into(), path));
        assert!(q.push("2\n".into(), path));
        assert!(!q.push("3\n".into(), path), "the queue is full");
        assert!(!q.push("4\n".into(), path));
        assert_eq!(q.dropped.load(Ordering::Relaxed), 2);
        assert_eq!(rx.try_iter().collect::<Vec<_>>(), ["1\n", "2\n"]);
        // room again
        assert!(q.push("5\n".into(), path));
        // a writer that is gone drops too
        drop(rx);
        assert!(!q.push("6\n".into(), path));
        assert_eq!(q.dropped.load(Ordering::Relaxed), 3);
    }

    #[test]
    fn configuration() {
        for bad in [
            json!({}),
            json!({"path": ""}),
            json!({"path": "/tmp/x", "match": vec![json!([]); 21]}),
        ] {
            assert!(FileLogger::from_conf(&bad).is_err(), "{bad}");
        }
    }

    #[test]
    fn review_file_queue_keeps_the_cap_and_counts_concurrent_drops() {
        assert_eq!(MAX_QUEUED, 8192);
        let (tx, rx) = sync_channel(MAX_QUEUED);
        let q = Queue::new(tx);
        let path = std::path::Path::new("slow.log");
        for i in 0..MAX_QUEUED {
            assert!(q.push(i.to_string(), path));
        }
        std::thread::scope(|s| {
            for _ in 0..8 {
                s.spawn(|| {
                    for _ in 0..128 {
                        assert!(!q.push("discard".into(), path));
                    }
                });
            }
        });
        assert_eq!(q.dropped.load(Ordering::Relaxed), 1024);
        assert!(rx.try_iter().eq((0..MAX_QUEUED).map(|i| i.to_string())));
        assert!(q.push("recovered".into(), path));
        assert_eq!(rx.try_recv().unwrap(), "recovered");
    }

    #[test]
    fn review_a_retired_file_drains_and_releases_its_queue() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("retired.log");
        let conf = json!({"path":path});
        let a = FileLogger::from_conf(&conf).unwrap();
        let b = FileLogger::from_conf(&conf).unwrap();
        assert!(Arc::ptr_eq(&a.writer, &b.writer));
        let weak = Arc::downgrade(&a.writer);
        assert!(a.writer.push("1\n".into(), &path));
        drop(a);
        assert!(b.writer.push("2\n".into(), &path));
        drop(b);
        assert_eq!(wait_lines(&path, 2), [json!(1), json!(2)]);
        let end = Instant::now() + Duration::from_secs(5);
        while Instant::now() < end && weak.strong_count() != 0 {
            std::thread::sleep(Duration::from_millis(10));
        }
        assert_eq!(
            weak.strong_count(),
            0,
            "the registry kept the idle queue alive"
        );
        assert!(!WRITERS.lock().unwrap().contains_key(&path));
    }

    #[test]
    fn report_deadline_survives_second_boundaries_and_late_callers() {
        let (tx, _rx) = sync_channel(1);
        let q = Queue::new(tx);
        assert!(q.claim_report(999));
        assert!(!q.claim_report(1000));
        assert!(!q.claim_report(998));
        assert!(!q.claim_report(1998));
        assert!(q.claim_report(1999));
    }
}
