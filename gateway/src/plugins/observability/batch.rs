// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! APISIX's batch processor: log entries are gathered and sent together
//! once `batch_max_size` of them are waiting, the logger has been idle for
//! `inactive_timeout`, or the oldest has waited `buffer_duration`. Failed
//! batches are retried `max_retry_count` times, `retry_delay` apart.
//!
//! Each logger instance owns one batcher. When a configuration change drops
//! the instance, the entries it holds are still sent.

use crate::plugins::{invalid, BuildError};
use log::error;
use serde_json::Value;
use std::future::Future;
use std::pin::Pin;
use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, OnceLock};
use std::time::Duration;
use tokio::sync::mpsc;
use tokio::time::Instant;

/// Entries waiting to be sent, per kind of logger, at most (APISIX's
/// default `max_pending_entries`); more are dropped.
pub const MAX_PENDING: usize = 8192;

#[derive(Debug, Clone)]
pub struct BatchConf {
    pub name: String,
    pub max_retry_count: u32,
    pub retry_delay: Duration,
    pub buffer_duration: Duration,
    pub inactive_timeout: Duration,
    pub batch_max_size: usize,
}

fn int(plugin: &str, conf: &Value, key: &str, min: i64, default: i64) -> Result<i64, BuildError> {
    match conf.get(key) {
        None | Some(Value::Null) => Ok(default),
        Some(v) => match v.as_i64() {
            Some(n) if n >= min => Ok(n),
            _ => Err(invalid(
                plugin,
                format!("{key} must be an integer of at least {min}"),
            )),
        },
    }
}

/// The batch fields every batched logger reads.
pub(crate) fn schema() -> Value {
    serde_json::json!({
        "type": "object",
        "properties": {
            "name": {"type": "string"},
            "max_retry_count": {"type": "integer", "minimum": 0, "default": 0},
            "retry_delay": {"type": "integer", "minimum": 0, "default": 1},
            "buffer_duration": {"type": "integer", "minimum": 1, "default": 60},
            "inactive_timeout": {"type": "integer", "minimum": 1, "default": 5},
            "batch_max_size": {"type": "integer", "minimum": 1, "default": 1000}
        }
    })
}

impl BatchConf {
    pub fn from_conf(plugin: &str, default_name: &str, conf: &Value) -> Result<Self, BuildError> {
        let secs = |key, min, default| {
            int(plugin, conf, key, min, default).map(|n| Duration::from_secs(n as u64))
        };
        Ok(BatchConf {
            name: match conf.get("name") {
                None | Some(Value::Null) => default_name.to_string(),
                Some(Value::String(s)) => s.clone(),
                Some(_) => return Err(invalid(plugin, "name must be a string")),
            },
            max_retry_count: int(plugin, conf, "max_retry_count", 0, 0)? as u32,
            retry_delay: secs("retry_delay", 0, 1)?,
            buffer_duration: secs("buffer_duration", 1, 60)?,
            inactive_timeout: secs("inactive_timeout", 1, 5)?,
            batch_max_size: int(plugin, conf, "batch_max_size", 1, 1000)? as usize,
        })
    }
}

pub type SinkFuture<'a> = Pin<Box<dyn Future<Output = Result<(), String>> + Send + 'a>>;

/// Why a batch, or part of it, was not delivered.
#[derive(Debug, PartialEq)]
pub enum SendError {
    /// Nothing is known to have been delivered: the batch is sent again.
    All(String),
    /// Only positions in `retry` may be sent again. An empty list also
    /// covers an ambiguous delivery that must not be replayed.
    Some { message: String, retry: Vec<usize> },
}

pub type ItemsFuture<'a> = Pin<Box<dyn Future<Output = Result<(), SendError>> + Send + 'a>>;

/// Where a logger sends its batches.
pub trait Sink: Send + Sync + 'static {
    /// Sends one batch; `batch_max_size` tells a single-entry batch from a
    /// batch that happens to hold one entry.
    fn send<'a>(&'a self, entries: &'a [Value], batch_max_size: usize) -> SinkFuture<'a>;

    /// [`send`](Sink::send), for a receiver that answers for each entry.
    fn send_items<'a>(&'a self, entries: &'a [Value], batch_max_size: usize) -> ItemsFuture<'a> {
        Box::pin(async move {
            self.send(entries, batch_max_size)
                .await
                .map_err(SendError::All)
        })
    }
}

/// The pending-entry count of a kind of logger, and when a drop was last
/// reported.
#[derive(Default)]
pub struct Backlog {
    pending: AtomicUsize,
    last_report: AtomicU64,
}

impl Backlog {
    pub const fn new() -> Self {
        Backlog {
            pending: AtomicUsize::new(0),
            last_report: AtomicU64::new(0),
        }
    }
}

pub struct Batcher {
    conf: Arc<BatchConf>,
    sink: Arc<dyn Sink>,
    backlog: &'static Backlog,
    tx: OnceLock<mpsc::UnboundedSender<Value>>,
}

impl std::fmt::Debug for Batcher {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Batcher").field("conf", &self.conf).finish()
    }
}

impl Batcher {
    pub fn new(conf: BatchConf, sink: Arc<dyn Sink>, backlog: &'static Backlog) -> Self {
        Batcher {
            conf: Arc::new(conf),
            sink,
            backlog,
            tx: OnceLock::new(),
        }
    }

    /// Queues an entry. The sending task starts with the first entry, on
    /// the runtime serving the request.
    pub fn push(&self, entry: Value) {
        if self.backlog.pending.load(Ordering::Relaxed) >= MAX_PENDING {
            let now = crate::plugins::security::csrf::now();
            if self.backlog.last_report.swap(now, Ordering::Relaxed) != now {
                error!(
                    "Batch Processor[{}] max pending entries limit exceeded. discarding entry.",
                    self.conf.name
                );
            }
            return;
        }
        if tokio::runtime::Handle::try_current().is_err() {
            return;
        }
        let tx = self.tx.get_or_init(|| {
            let (tx, rx) = mpsc::unbounded_channel();
            tokio::spawn(run(rx, self.conf.clone(), self.sink.clone(), self.backlog));
            tx
        });
        self.backlog.pending.fetch_add(1, Ordering::Relaxed);
        if tx.send(entry).is_err() {
            self.backlog.pending.fetch_sub(1, Ordering::Relaxed);
        }
    }
}

async fn run(
    mut rx: mpsc::UnboundedReceiver<Value>,
    conf: Arc<BatchConf>,
    sink: Arc<dyn Sink>,
    backlog: &'static Backlog,
) {
    let mut closed = false;
    while !closed {
        let Some(first) = rx.recv().await else {
            break;
        };
        let mut batch = vec![first];
        let started = Instant::now();
        let mut last = started;
        while batch.len() < conf.batch_max_size {
            let deadline = (last + conf.inactive_timeout).min(started + conf.buffer_duration);
            match tokio::time::timeout_at(deadline, rx.recv()).await {
                Ok(Some(e)) => {
                    batch.push(e);
                    last = Instant::now();
                }
                Ok(None) => {
                    closed = true;
                    break;
                }
                Err(_) => break,
            }
        }
        tokio::spawn(process(batch, conf.clone(), sink.clone(), backlog));
    }
}

async fn process(
    batch: Vec<Value>,
    conf: Arc<BatchConf>,
    sink: Arc<dyn Sink>,
    backlog: &'static Backlog,
) {
    let mut pending = batch;
    let mut failures = 0;
    loop {
        let error = match sink.send_items(&pending, conf.batch_max_size).await {
            Ok(()) => break,
            Err(e) => e,
        };
        let message = match error {
            SendError::All(message) => message,
            SendError::Some { message, retry } => {
                // Free slots immediately, including when the remaining
                // documents will spend a long time waiting for a retry.
                let before = pending.len();
                let mut keep = vec![false; before];
                for i in retry {
                    if let Some(slot) = keep.get_mut(i) {
                        *slot = true;
                    }
                }
                let mut keep = keep.into_iter();
                pending.retain(|_| keep.next().unwrap_or(false));
                pending.shrink_to_fit();
                backlog
                    .pending
                    .fetch_sub(before - pending.len(), Ordering::Relaxed);
                message
            }
        };
        error!(
            "Batch Processor[{}] failed to process entries: {message}",
            conf.name
        );
        if pending.is_empty() {
            break;
        }
        failures += 1;
        if failures > conf.max_retry_count {
            error!(
                "Batch Processor[{}] exceeded the max_retry_count[{failures}] dropping the entries",
                conf.name
            );
            break;
        }
        tokio::time::sleep(conf.retry_delay).await;
    }
    backlog.pending.fetch_sub(pending.len(), Ordering::Relaxed);
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    use std::sync::Mutex;

    /// Records the batches; fails the first `fail` sends.
    #[derive(Default)]
    struct Recorder {
        batches: Mutex<Vec<Vec<Value>>>,
        fail: AtomicUsize,
        calls: AtomicUsize,
    }

    impl Sink for Recorder {
        fn send<'a>(&'a self, entries: &'a [Value], _: usize) -> SinkFuture<'a> {
            Box::pin(async move {
                self.calls.fetch_add(1, Ordering::SeqCst);
                if self.fail.load(Ordering::SeqCst) > 0 {
                    self.fail.fetch_sub(1, Ordering::SeqCst);
                    return Err("down".into());
                }
                self.batches.lock().unwrap().push(entries.to_vec());
                Ok(())
            })
        }
    }

    fn conf(size: usize) -> BatchConf {
        BatchConf {
            name: "test".into(),
            max_retry_count: 0,
            retry_delay: Duration::from_millis(10),
            buffer_duration: Duration::from_millis(400),
            inactive_timeout: Duration::from_millis(50),
            batch_max_size: size,
        }
    }

    fn backlog() -> &'static Backlog {
        Box::leak(Box::default())
    }

    async fn settle() {
        tokio::time::sleep(Duration::from_millis(150)).await;
    }

    #[tokio::test]
    async fn full_batches_go_at_once_and_the_rest_when_idle() {
        let sink = Arc::new(Recorder::default());
        let b = Batcher::new(conf(2), sink.clone(), backlog());
        for i in 0..3 {
            b.push(json!(i));
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
        assert_eq!(*sink.batches.lock().unwrap(), [vec![json!(0), json!(1)]]);
        settle().await;
        assert_eq!(sink.batches.lock().unwrap()[1], [json!(2)]);
        assert_eq!(b.backlog.pending.load(Ordering::SeqCst), 0);
    }

    #[tokio::test]
    async fn a_steady_trickle_is_cut_at_buffer_duration() {
        let sink = Arc::new(Recorder::default());
        let b = Batcher::new(conf(1000), sink.clone(), backlog());
        // never idle for 50 ms, but the batch is cut at 400 ms
        for i in 0..20 {
            b.push(json!(i));
            tokio::time::sleep(Duration::from_millis(30)).await;
        }
        settle().await;
        let batches = sink.batches.lock().unwrap();
        assert!(batches.len() >= 2, "{batches:?}");
        assert_eq!(batches.iter().map(Vec::len).sum::<usize>(), 20);
    }

    #[tokio::test]
    async fn failed_batches_are_retried_then_dropped() {
        let sink = Arc::new(Recorder::default());
        sink.fail.store(1, Ordering::SeqCst);
        let mut c = conf(1);
        c.max_retry_count = 1;
        let b = Batcher::new(c, sink.clone(), backlog());
        b.push(json!("a"));
        settle().await;
        assert_eq!(*sink.batches.lock().unwrap(), [vec![json!("a")]]);

        sink.fail.store(5, Ordering::SeqCst);
        b.push(json!("b"));
        settle().await;
        assert_eq!(
            sink.batches.lock().unwrap().len(),
            1,
            "dropped after one retry"
        );
        assert_eq!(sink.calls.load(Ordering::SeqCst), 4);
        assert_eq!(b.backlog.pending.load(Ordering::SeqCst), 0);
    }

    /// Refuses the entry `"retry"` once, through send_items.
    #[derive(Default)]
    struct PerItem {
        batches: Mutex<Vec<Vec<Value>>>,
    }

    impl Sink for PerItem {
        fn send<'a>(&'a self, entries: &'a [Value], _: usize) -> SinkFuture<'a> {
            Box::pin(async move {
                self.batches.lock().unwrap().push(entries.to_vec());
                Ok(())
            })
        }
        fn send_items<'a>(&'a self, entries: &'a [Value], _: usize) -> ItemsFuture<'a> {
            Box::pin(async move {
                let first = self.batches.lock().unwrap().is_empty();
                self.batches.lock().unwrap().push(entries.to_vec());
                let retry: Vec<usize> = (0..entries.len())
                    .filter(|&i| first && entries[i] == json!("retry"))
                    .collect();
                if !first {
                    return Ok(());
                }
                Err(SendError::Some {
                    message: "1 of 3 entries failed".into(),
                    retry,
                })
            })
        }
    }

    #[tokio::test]
    async fn only_the_entries_left_undelivered_are_sent_again() {
        let sink = Arc::new(PerItem::default());
        let mut c = conf(3);
        c.max_retry_count = 1;
        let b = Batcher::new(c, sink.clone(), backlog());
        for e in ["ok", "retry", "refused"] {
            b.push(json!(e));
        }
        settle().await;
        assert_eq!(
            *sink.batches.lock().unwrap(),
            [
                vec![json!("ok"), json!("retry"), json!("refused")],
                vec![json!("retry")]
            ]
        );
        assert_eq!(b.backlog.pending.load(Ordering::SeqCst), 0);
    }

    #[tokio::test]
    async fn entries_held_by_a_dropped_batcher_are_still_sent() {
        let sink = Arc::new(Recorder::default());
        let mut c = conf(1000);
        c.inactive_timeout = Duration::from_secs(60);
        c.buffer_duration = Duration::from_secs(60);
        let b = Batcher::new(c, sink.clone(), backlog());
        b.push(json!(1));
        drop(b);
        settle().await;
        assert_eq!(*sink.batches.lock().unwrap(), [vec![json!(1)]]);
    }

    #[tokio::test]
    async fn the_backlog_is_capped() {
        let sink = Arc::new(Recorder::default());
        let backlog = backlog();
        backlog.pending.store(MAX_PENDING, Ordering::SeqCst);
        let b = Batcher::new(conf(1), sink.clone(), backlog);
        b.push(json!(1));
        settle().await;
        assert!(sink.batches.lock().unwrap().is_empty());
    }

    #[test]
    fn configuration_defaults_and_limits() {
        let c = BatchConf::from_conf("p", "p logger", &json!({})).unwrap();
        assert_eq!(c.name, "p logger");
        assert_eq!(c.batch_max_size, 1000);
        assert_eq!(c.inactive_timeout, Duration::from_secs(5));
        assert_eq!(c.buffer_duration, Duration::from_secs(60));
        assert_eq!(c.retry_delay, Duration::from_secs(1));
        assert_eq!(c.max_retry_count, 0);
        for bad in [
            json!({"batch_max_size": 0}),
            json!({"inactive_timeout": 0}),
            json!({"buffer_duration": 0}),
            json!({"retry_delay": -1}),
            json!({"max_retry_count": -1}),
            json!({"name": 1}),
        ] {
            assert!(BatchConf::from_conf("p", "x", &bad).is_err(), "{bad}");
        }
    }

    #[tokio::test]
    async fn review_only_unresolved_entries_reserve_backlog_during_retries() {
        struct Outcomes {
            backlog: &'static Backlog,
            seen: Mutex<Vec<(Vec<Value>, usize)>>,
        }
        impl Sink for Outcomes {
            fn send<'a>(&'a self, _: &'a [Value], _: usize) -> SinkFuture<'a> {
                unreachable!()
            }
            fn send_items<'a>(&'a self, entries: &'a [Value], _: usize) -> ItemsFuture<'a> {
                Box::pin(async move {
                    let mut seen = self.seen.lock().unwrap();
                    seen.push((
                        entries.to_vec(),
                        self.backlog.pending.load(Ordering::SeqCst),
                    ));
                    match seen.len() {
                        1 => Err(SendError::Some {
                            message: "two temporary failures".into(),
                            retry: vec![1, 3],
                        }),
                        2 => Err(SendError::All("transport error".into())),
                        3 => Err(SendError::Some {
                            message: "one temporary failure".into(),
                            retry: vec![1],
                        }),
                        _ => Ok(()),
                    }
                })
            }
        }
        let backlog = backlog();
        let entries = vec![json!("a"), json!("b"), json!("c"), json!("d")];
        backlog.pending.store(entries.len(), Ordering::SeqCst);
        let sink = Arc::new(Outcomes {
            backlog,
            seen: Mutex::default(),
        });
        let mut opts = conf(4);
        opts.max_retry_count = 3;
        opts.retry_delay = Duration::ZERO;
        process(entries.clone(), Arc::new(opts), sink.clone(), backlog).await;
        assert_eq!(
            *sink.seen.lock().unwrap(),
            [
                (entries, 4),
                (vec![json!("b"), json!("d")], 2),
                (vec![json!("b"), json!("d")], 2),
                (vec![json!("d")], 1)
            ]
        );
        assert_eq!(backlog.pending.load(Ordering::SeqCst), 0);
    }
}
