// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! A data plane's side of the log store: a queue the proxy hands records to
//! without waiting, and a thread of its own that gathers them into batches
//! and sends them to the log store (`fuseone-gw logs serve --wal-dir`),
//! `POST /v1/ingest`, as gzipped NDJSON.
//!
//! The data plane keeps nothing on disk and holds no bucket credentials.
//! While the log store cannot be reached, batches wait in memory, up to the
//! pending cap, and are sent again in order once it is back; past the cap,
//! new records are dropped. A batch the log store kept may be sent twice
//! (its answer lost): the copies are dropped by id when read.

use std::collections::VecDeque;
use std::io::Write;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::mpsc::{self, Receiver, RecvTimeoutError, SyncSender, TrySendError};
use std::sync::{Arc, OnceLock};
use std::time::{Duration, Instant};

use log::{error, warn};

use crate::logstore::record::Record;
use crate::metrics::metrics;

/// Records waiting for the thread. Past it they are dropped.
const QUEUE: usize = 65_536;
/// Records the thread takes from the queue before it looks at its batches.
const ROUND: usize = 4_096;
/// How long the thread waits for records before looking at the clock.
const TICK: Duration = Duration::from_millis(100);
/// Longest wait after a failed send.
const MAX_BACKOFF: Duration = Duration::from_secs(30);

/// Where and how records are sent.
#[derive(Clone, Debug)]
pub struct Config {
    /// The log store, `http(s)://host:port`.
    pub url: String,
    /// Bearer token the log store expects (its --ingest-token).
    pub token: Option<String>,
    /// The environment the records are filed under.
    pub environment: String,
    /// Longest a record waits before its batch is sent.
    pub batch_interval: Duration,
    /// Records in a batch at most.
    pub batch_records: usize,
    /// NDJSON bytes in a batch at most (before gzip).
    pub batch_bytes: usize,
    /// NDJSON bytes waiting, past which new records are dropped.
    pub max_pending_bytes: u64,
    /// Longest a send may take.
    pub timeout: Duration,
}

impl Config {
    pub fn new(url: impl Into<String>) -> Config {
        Config {
            url: url.into(),
            token: None,
            environment: "default".into(),
            batch_interval: Duration::from_secs(1),
            batch_records: 5_000,
            batch_bytes: 4 << 20,
            max_pending_bytes: 64 << 20,
            timeout: Duration::from_secs(10),
        }
    }
}

/// Checks a --log-store URL: the log store's address, not a bucket.
pub fn check_url(url: &str) -> Result<String, String> {
    let bucket = || {
        format!(
            "{url}: the data plane sends its records to the log store, \
             http(s)://host:port; the bucket is the log store's own \
             (fuseone-gw logs serve --store ... --wal-dir ...)"
        )
    };
    let u = url::Url::parse(url).map_err(|_| bucket())?;
    match u.scheme() {
        "http" | "https" if u.host_str().is_some_and(|h| !h.is_empty()) => {
            Ok(url.trim_end_matches('/').to_string())
        }
        "http" | "https" => Err(format!("{url}: no host")),
        _ => Err(bucket()),
    }
}

pub enum Msg {
    /// A record as its NDJSON line, its bytes taken from the [`Budget`].
    Record(Vec<u8>),
    /// Send what is waiting and stop; answered when done.
    Stop(Duration, mpsc::Sender<()>),
}

/// The NDJSON bytes waiting, in the queue and in batches, against
/// `max_pending_bytes`: taken when the proxy hands a record over, given
/// back when its batch is kept, refused or dropped.
#[derive(Clone)]
pub struct Budget {
    used: Arc<AtomicU64>,
    max: u64,
}

impl Budget {
    fn new(max: u64) -> Budget {
        Budget {
            used: Arc::new(AtomicU64::new(0)),
            max,
        }
    }

    /// Takes `n` bytes; false past the cap.
    fn take(&self, n: u64) -> bool {
        let mut u = self.used.load(Ordering::Acquire);
        loop {
            if u.saturating_add(n) > self.max {
                return false;
            }
            match self
                .used
                .compare_exchange_weak(u, u + n, Ordering::AcqRel, Ordering::Acquire)
            {
                Ok(_) => return true,
                Err(now) => u = now,
            }
        }
    }

    fn give(&self, n: u64) {
        let mut u = self.used.load(Ordering::Acquire);
        loop {
            match self.used.compare_exchange_weak(
                u,
                u.saturating_sub(n),
                Ordering::AcqRel,
                Ordering::Acquire,
            ) {
                Ok(_) => return,
                Err(now) => u = now,
            }
        }
    }

    pub fn used(&self) -> u64 {
        self.used.load(Ordering::Acquire)
    }
}

struct Sink {
    tx: SyncSender<Msg>,
    budget: Budget,
}

static SINK: OnceLock<Sink> = OnceLock::new();

/// Whether this process sends its access logs to a log store.
pub fn enabled() -> bool {
    SINK.get().is_some()
}

/// Hands a record to the log store, never waiting.
pub fn record(r: Record) {
    if let Some(sink) = SINK.get() {
        offer(&sink.tx, &sink.budget, r);
    }
}

fn line(r: &Record) -> Option<Vec<u8>> {
    let mut line = serde_json::to_vec(r).ok()?;
    line.push(b'\n');
    Some(line)
}

fn offer(tx: &SyncSender<Msg>, budget: &Budget, r: Record) {
    let dropped = || {
        metrics()
            .logstore_records
            .with_label_values(&["dropped"])
            .inc()
    };
    let Some(line) = line(&r) else {
        return dropped();
    };
    let n = line.len() as u64;
    if !budget.take(n) {
        return dropped();
    }
    match tx.try_send(Msg::Record(line)) {
        Ok(()) => {}
        Err(TrySendError::Full(_)) | Err(TrySendError::Disconnected(_)) => {
            budget.give(n);
            dropped();
        }
    }
}

/// Starts the thread for this process.
pub fn start(config: Config) -> Result<(), String> {
    let shipper = Shipper::new(config)?;
    let (tx, rx) = mpsc::sync_channel(QUEUE);
    let budget = shipper.budget();
    SINK.set(Sink { tx, budget })
        .map_err(|_| "the log store is already started".to_string())?;
    std::thread::Builder::new()
        .name("logstore".into())
        .spawn(move || run(shipper, rx, TICK))
        .map_err(|e| format!("log store thread: {e}"))?;
    Ok(())
}

/// Sends what is waiting and stops the thread, waiting at most `wait`.
pub fn stop(wait: Duration) {
    if let Some(sink) = SINK.get() {
        let (done, rx) = mpsc::channel();
        if sink.tx.send(Msg::Stop(wait, done)).is_ok() {
            let _ = rx.recv_timeout(wait + Duration::from_secs(1));
        }
    }
}

/// A batch ready to send.
struct Batch {
    body: Vec<u8>,
    records: usize,
    raw: u64,
}

impl Batch {
    fn new(raw: &[u8], records: usize) -> Batch {
        let mut gz = flate2::write::GzEncoder::new(Vec::new(), flate2::Compression::fast());
        let body = gz
            .write_all(raw)
            .and_then(|_| gz.finish())
            .unwrap_or_default();
        Batch {
            body,
            records,
            raw: raw.len() as u64,
        }
    }

    /// Its two halves, for a log store that cannot take it whole.
    fn halves(&self) -> Option<(Batch, Batch)> {
        use std::io::Read;
        if self.records < 2 {
            return None;
        }
        let mut raw = Vec::new();
        flate2::read::GzDecoder::new(&self.body[..])
            .read_to_end(&mut raw)
            .ok()?;
        let ends: Vec<usize> = raw
            .iter()
            .enumerate()
            .filter(|(_, b)| **b == b'\n')
            .map(|(i, _)| i + 1)
            .collect();
        let half = ends.len() / 2;
        let cut = *ends.get(half.checked_sub(1)?)?;
        Some((
            Batch::new(&raw[..cut], half),
            Batch::new(&raw[cut..], ends.len() - half),
        ))
    }
}

/// How a send went.
#[derive(Debug, PartialEq)]
pub enum Sent {
    /// Every waiting batch was kept or refused.
    Done,
    /// A batch could not be sent; it waits for the next try.
    Failed(String),
}

pub struct Shipper {
    config: Config,
    endpoint: String,
    client: reqwest::Client,
    open: Vec<u8>,
    open_records: usize,
    open_since: Option<Instant>,
    ready: VecDeque<Batch>,
    budget: Budget,
}

impl Shipper {
    pub fn new(config: Config) -> Result<Shipper, String> {
        let base = check_url(&config.url)?;
        let endpoint = format!(
            "{base}/v1/ingest?environment={}",
            url::form_urlencoded::byte_serialize(config.environment.as_bytes()).collect::<String>()
        );
        let budget = Budget::new(config.max_pending_bytes);
        let client = reqwest::Client::builder()
            .timeout(config.timeout)
            .build()
            .map_err(|e| format!("log store client: {e}"))?;
        Ok(Shipper {
            config,
            endpoint,
            client,
            open: Vec::new(),
            open_records: 0,
            open_since: None,
            ready: VecDeque::new(),
            budget,
        })
    }

    /// The bytes waiting, for the proxy's side of the queue.
    pub fn budget(&self) -> Budget {
        self.budget.clone()
    }

    /// Adds a record to the open batch; false if it was dropped.
    pub fn push(&mut self, r: &Record) -> bool {
        let Some(line) = line(r) else {
            return false;
        };
        if !self.budget.take(line.len() as u64) {
            return false;
        }
        self.push_line(&line);
        true
    }

    /// Adds a line whose bytes were taken from the budget.
    fn push_line(&mut self, line: &[u8]) {
        if self.open.len() + line.len() > self.config.batch_bytes {
            self.seal();
        }
        self.open.extend_from_slice(line);
        self.open_records += 1;
        self.open_since.get_or_insert_with(Instant::now);
        if self.open_records >= self.config.batch_records {
            self.seal();
        }
    }

    /// Closes the open batch, if any, for sending.
    pub fn seal(&mut self) {
        if self.open_records == 0 {
            return;
        }
        let raw = std::mem::take(&mut self.open);
        self.ready.push_back(Batch::new(&raw, self.open_records));
        self.open_records = 0;
        self.open_since = None;
    }

    /// Whether the open batch has waited long enough.
    pub fn due(&self) -> bool {
        self.open_since
            .is_some_and(|t| t.elapsed() >= self.config.batch_interval)
    }

    /// Records waiting, open or ready.
    pub fn waiting(&self) -> usize {
        self.open_records + self.ready.iter().map(|b| b.records).sum::<usize>()
    }

    /// Whether a batch is ready to send.
    pub fn has_ready(&self) -> bool {
        !self.ready.is_empty()
    }

    /// Sends the ready batches in order, stopping at the first that fails.
    pub async fn send(&mut self) -> Sent {
        let m = metrics();
        while let Some(batch) = self.ready.front() {
            let mut req = self
                .client
                .post(&self.endpoint)
                .header("content-type", "application/x-ndjson")
                .header("content-encoding", "gzip")
                .body(batch.body.clone());
            if let Some(t) = &self.config.token {
                req = req.bearer_auth(t);
            }
            let (records, raw) = (batch.records as u64, batch.raw);
            match req.send().await {
                Ok(resp) if resp.status().is_success() => {
                    m.logstore_batches.with_label_values(&["ok"]).inc();
                    m.logstore_records
                        .with_label_values(&["accepted"])
                        .inc_by(records);
                }
                Ok(resp) if resp.status().as_u16() == 413 && batch.records > 1 => {
                    // Larger than the log store keeps waiting: in halves.
                    if let Some((a, b)) = batch.halves() {
                        self.ready.pop_front();
                        self.ready.push_front(b);
                        self.ready.push_front(a);
                        continue;
                    }
                    m.logstore_batches.with_label_values(&["refused"]).inc();
                    m.logstore_records
                        .with_label_values(&["error"])
                        .inc_by(records);
                }
                Ok(resp) if matches!(resp.status().as_u16(), 400 | 413 | 422) => {
                    let status = resp.status();
                    let text = resp.text().await.unwrap_or_default();
                    error!("log store refused a batch of {records} records: {status} {text}");
                    m.logstore_batches.with_label_values(&["refused"]).inc();
                    m.logstore_records
                        .with_label_values(&["error"])
                        .inc_by(records);
                }
                Ok(resp) => {
                    let status = resp.status();
                    let text = resp.text().await.unwrap_or_default();
                    m.logstore_batches.with_label_values(&["error"]).inc();
                    return Sent::Failed(format!("{status} {}", text.trim()));
                }
                Err(e) => {
                    m.logstore_batches.with_label_values(&["error"]).inc();
                    return Sent::Failed(e.to_string());
                }
            }
            self.ready.pop_front();
            self.budget.give(raw);
        }
        Sent::Done
    }
}

/// The thread's loop.
pub fn run(mut shipper: Shipper, rx: Receiver<Msg>, tick: Duration) {
    let rt = match tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
    {
        Ok(rt) => rt,
        Err(e) => return error!("log store: runtime: {e}"),
    };
    let m = metrics();
    let mut backoff = Duration::ZERO;
    let mut retry_at: Option<Instant> = None;
    let dropped = |n: u64| m.logstore_records.with_label_values(&["dropped"]).inc_by(n);
    loop {
        let mut stop = None;
        let mut taken = 0;
        match rx.recv_timeout(tick) {
            Ok(msg) => {
                let mut next = Some(msg);
                while let Some(msg) = next.take() {
                    match msg {
                        Msg::Record(line) => shipper.push_line(&line),
                        Msg::Stop(wait, done) => {
                            stop = Some((wait, done));
                            break;
                        }
                    }
                    taken += 1;
                    if taken < ROUND {
                        next = rx.try_recv().ok();
                    }
                }
            }
            Err(RecvTimeoutError::Timeout) => {}
            Err(RecvTimeoutError::Disconnected) => return,
        }
        if let Some((wait, done)) = stop {
            shipper.seal();
            let deadline = Instant::now() + wait;
            while shipper.has_ready() && Instant::now() < deadline {
                if let Sent::Failed(e) = rt.block_on(shipper.send()) {
                    warn!("log store: {e}; trying again before stopping");
                    std::thread::sleep(
                        Duration::from_millis(500)
                            .min(deadline.saturating_duration_since(Instant::now())),
                    );
                }
            }
            let left = shipper.waiting() as u64;
            if left > 0 {
                error!("log store: {left} records not sent before stopping");
                dropped(left);
            }
            m.logstore_pending.set(0);
            let _ = done.send(());
            return;
        }
        if shipper.due() {
            shipper.seal();
        }
        if shipper.has_ready() && retry_at.is_none_or(|t| Instant::now() >= t) {
            match rt.block_on(shipper.send()) {
                Sent::Done => {
                    backoff = Duration::ZERO;
                    retry_at = None;
                }
                Sent::Failed(e) => {
                    backoff = (backoff * 2).clamp(Duration::from_millis(500), MAX_BACKOFF);
                    retry_at = Some(Instant::now() + backoff);
                    error!(
                        "log store: {e}; {} records waiting, trying again in {}ms",
                        shipper.waiting(),
                        backoff.as_millis()
                    );
                }
            }
        }
        m.logstore_pending.set(shipper.waiting() as i64);
    }
}

#[cfg(test)]
pub(crate) mod tests {
    use super::*;
    use crate::logstore::parquet::tests::sample;
    use std::io::{BufRead, BufReader, Read};
    use std::net::TcpListener;
    use std::sync::{Arc, Mutex};

    /// A request the fake log store kept.
    #[derive(Debug, Clone)]
    pub struct Got {
        pub target: String,
        pub authorization: Option<String>,
        pub encoding: Option<String>,
        pub records: Vec<Record>,
    }

    /// A log store answering each request with the next of `statuses`
    /// (200 once they run out), keeping what it answered 200 to.
    pub fn fake_store(statuses: Vec<u16>) -> (String, Arc<Mutex<Vec<Got>>>) {
        let l = TcpListener::bind("127.0.0.1:0").unwrap();
        let url = format!("http://{}", l.local_addr().unwrap());
        let got = Arc::new(Mutex::new(vec![]));
        let seen = got.clone();
        std::thread::spawn(move || {
            let mut statuses = statuses.into_iter();
            for conn in l.incoming() {
                let Ok(mut conn) = conn else { return };
                let mut r = BufReader::new(conn.try_clone().unwrap());
                loop {
                    let mut line = String::new();
                    if r.read_line(&mut line).unwrap_or(0) == 0 {
                        break;
                    }
                    let target = line.split(' ').nth(1).unwrap_or("").to_string();
                    let (mut len, mut auth, mut enc) = (0usize, None, None);
                    loop {
                        let mut h = String::new();
                        r.read_line(&mut h).unwrap();
                        let h = h.trim_end();
                        if h.is_empty() {
                            break;
                        }
                        let (k, v) = h.split_once(':').unwrap();
                        match k.to_ascii_lowercase().as_str() {
                            "content-length" => len = v.trim().parse().unwrap(),
                            "authorization" => auth = Some(v.trim().to_string()),
                            "content-encoding" => enc = Some(v.trim().to_string()),
                            _ => {}
                        }
                    }
                    let mut body = vec![0; len];
                    r.read_exact(&mut body).unwrap();
                    let mut raw = String::new();
                    flate2::read::GzDecoder::new(&body[..])
                        .read_to_string(&mut raw)
                        .unwrap();
                    let status = statuses.next().unwrap_or(200);
                    if status == 200 {
                        seen.lock().unwrap().push(Got {
                            target,
                            authorization: auth,
                            encoding: enc,
                            records: raw
                                .lines()
                                .map(|l| serde_json::from_str(l).unwrap())
                                .collect(),
                        });
                    }
                    let _ = write!(conn, "HTTP/1.1 {status} X\r\ncontent-length: 2\r\n\r\n{{}}");
                }
            }
        });
        (url, got)
    }

    fn config(url: &str) -> Config {
        let mut c = Config::new(url);
        c.token = Some("t0ken".into());
        c.environment = "prod".into();
        c.batch_records = 3;
        c
    }

    #[test]
    fn urls_name_the_log_store_not_a_bucket() {
        assert_eq!(check_url("http://logs:9095/").unwrap(), "http://logs:9095");
        assert!(check_url("https://logs.example").is_ok());
        for bad in ["s3://bucket/x", "/var/logs", "file:///x", "http://", "logs"] {
            assert!(check_url(bad).is_err(), "{bad}");
        }
    }

    #[tokio::test]
    async fn records_go_in_batches_of_gzipped_ndjson() {
        let (url, got) = fake_store(vec![]);
        let mut s = Shipper::new(config(&url)).unwrap();
        let sent: Vec<Record> = (0..4).map(sample).collect();
        for r in &sent {
            assert!(s.push(r));
        }
        // Three make a batch; the fourth waits for its interval.
        assert_eq!(s.waiting(), 4);
        assert_eq!(s.send().await, Sent::Done);
        assert_eq!(s.waiting(), 1);
        s.seal();
        assert_eq!(s.send().await, Sent::Done);
        let got = got.lock().unwrap();
        assert_eq!(got.len(), 2);
        assert_eq!(got[0].target, "/v1/ingest?environment=prod");
        assert_eq!(got[0].authorization.as_deref(), Some("Bearer t0ken"));
        assert_eq!(got[0].encoding.as_deref(), Some("gzip"));
        assert_eq!(got[0].records, sent[..3]);
        assert_eq!(got[1].records, sent[3..]);
    }

    #[tokio::test]
    async fn failed_batches_wait_and_go_again_in_order() {
        // A 503 fails the send; 400 refuses a batch for good.
        let (url, got) = fake_store(vec![503, 200, 400]);
        let mut s = Shipper::new(config(&url)).unwrap();
        let sent: Vec<Record> = (0..9).map(sample).collect();
        for r in &sent {
            s.push(r);
        }
        assert!(matches!(s.send().await, Sent::Failed(_)));
        assert_eq!(s.waiting(), 9);
        // The first batch is kept, the second refused, the third kept.
        assert_eq!(s.send().await, Sent::Done);
        assert_eq!(s.waiting(), 0);
        let got = got.lock().unwrap();
        let ids: Vec<_> = got
            .iter()
            .flat_map(|g| g.records.iter().map(|r| r.id))
            .collect();
        let want: Vec<_> = [0, 1, 2, 6, 7, 8].map(|i| sent[i].id).to_vec();
        assert_eq!(ids, want);
    }

    // A log store whose cap is below a batch refuses it with 413: halves
    // are sent instead, down to single records.
    #[tokio::test]
    async fn a_batch_too_large_for_the_log_store_is_split() {
        let (url, got) = fake_store(vec![413, 413]);
        let mut c = config(&url);
        c.batch_records = 100;
        let mut s = Shipper::new(c).unwrap();
        for i in 0..4 {
            assert!(s.push(&sample(i)));
        }
        s.seal();
        assert_eq!(s.send().await, Sent::Done);
        let got = got.lock().unwrap();
        let sizes: Vec<usize> = got.iter().map(|g| g.records.len()).collect();
        assert_eq!(sizes, [1, 1, 2], "{got:?}");
        let mut times: Vec<i64> = got
            .iter()
            .flat_map(|g| g.records.iter().map(|r| r.time_ns))
            .collect();
        times.sort();
        let want: Vec<i64> = (0..4).map(|i| sample(i).time_ns).collect();
        assert_eq!(times, want, "each record once");
        assert_eq!(s.budget().used(), 0);
    }

    #[tokio::test]
    async fn past_the_cap_new_records_are_dropped() {
        let (url, _) = fake_store(vec![]);
        let mut c = config(&url);
        let line = serde_json::to_vec(&sample(0)).unwrap().len() as u64 + 1;
        c.max_pending_bytes = line * 2 + line / 2;
        let mut s = Shipper::new(c).unwrap();
        assert!(s.push(&sample(0)));
        assert!(s.push(&sample(1)));
        assert!(!s.push(&sample(2)));
        s.seal();
        assert_eq!(s.send().await, Sent::Done);
        assert!(s.push(&sample(3)), "room again once sent");
    }

    #[test]
    fn the_thread_sends_when_due_and_on_stop() {
        let (url, got) = fake_store(vec![]);
        let mut c = config(&url);
        c.batch_records = 1000;
        c.batch_interval = Duration::from_millis(50);
        let (tx, rx) = mpsc::sync_channel(16);
        let shipper = Shipper::new(c).unwrap();
        let budget = shipper.budget();
        let thread = std::thread::spawn(move || run(shipper, rx, Duration::from_millis(10)));
        offer(&tx, &budget, sample(0));
        let deadline = Instant::now() + Duration::from_secs(5);
        while got.lock().unwrap().is_empty() {
            assert!(Instant::now() < deadline, "not sent by the interval");
            std::thread::sleep(Duration::from_millis(10));
        }
        offer(&tx, &budget, sample(1));
        let (done, wait) = mpsc::channel();
        tx.send(Msg::Stop(Duration::from_secs(5), done)).unwrap();
        wait.recv_timeout(Duration::from_secs(10)).unwrap();
        thread.join().unwrap();
        let n: usize = got.lock().unwrap().iter().map(|g| g.records.len()).sum();
        assert_eq!(n, 2);
    }

    // While the thread waits on the network, what the proxy queues counts
    // against the same cap as the batches.
    #[test]
    fn records_queued_count_against_the_cap() {
        let mut c = config("http://127.0.0.1:9");
        let line = serde_json::to_vec(&sample(0)).unwrap().len() as u64 + 1;
        c.max_pending_bytes = line * 2 + line / 2;
        let s = Shipper::new(c).unwrap();
        let budget = s.budget();
        let (tx, rx) = mpsc::sync_channel(16);
        offer(&tx, &budget, sample(0));
        offer(&tx, &budget, sample(1));
        offer(&tx, &budget, sample(2));
        assert_eq!(rx.try_iter().count(), 2, "the third is past the cap");
        assert!(budget.used() <= line * 2 + line / 2);
    }

    #[test]
    fn a_full_queue_drops_without_waiting() {
        let (tx, _rx) = mpsc::sync_channel(1);
        let budget = Budget::new(u64::MAX);
        let before = metrics()
            .logstore_records
            .with_label_values(&["dropped"])
            .get();
        offer(&tx, &budget, sample(0));
        offer(&tx, &budget, sample(1));
        let after = metrics()
            .logstore_records
            .with_label_values(&["dropped"])
            .get();
        assert!(after > before);
    }
}
