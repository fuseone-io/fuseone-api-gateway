// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The writer's uploads in parts against a bucket that fails a part, the
//! completion or the abort: no record is lost, the file is sent again
//! whole, and an abort that fails is told. No external service, and the
//! writer's buffer sizes as they are.
use async_trait::async_trait;
use base64::{engine::general_purpose::STANDARD, Engine};
use fuseone_gw::logstore::{
    bucket::Bucket,
    parquet,
    record::Record,
    writer::{Config, Writer},
};
use futures::{stream::BoxStream, TryStreamExt};
use object_store::{
    memory::InMemory, path::Path, CopyOptions, GetOptions, GetResult, ListResult, MultipartUpload,
    ObjectMeta, ObjectStore, ObjectStoreExt, PutMultipartOptions, PutOptions, PutPayload,
    PutResult, Result, UploadPart,
};
use rand::{rngs::StdRng, RngCore, SeedableRng};
use std::sync::{Arc, Mutex};

const T: i64 = 1_797_933_600_000_000_000;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Fault {
    Part,
    Complete,
    PartAndAbort,
}
#[derive(Debug, Default)]
struct Trace {
    paths: Vec<Path>,
    part_sizes: Vec<usize>,
    completes: usize,
    aborts: usize,
    active: usize,
}
type Shared = Arc<Mutex<Trace>>;
#[derive(Debug)]
struct Store {
    inner: InMemory,
    trace: Shared,
    first: Fault,
}
#[derive(Debug)]
struct Session {
    inner: Box<dyn MultipartUpload>,
    trace: Shared,
    fault: Option<Fault>,
    n: usize,
}
fn problem(message: &'static str) -> object_store::Error {
    object_store::Error::Generic {
        store: "review",
        source: message.into(),
    }
}
#[async_trait]
impl MultipartUpload for Session {
    fn put_part(&mut self, data: PutPayload) -> UploadPart {
        self.n += 1;
        self.trace
            .lock()
            .unwrap()
            .part_sizes
            .push(data.content_length());
        if self.n == 2 && matches!(self.fault, Some(Fault::Part | Fault::PartAndAbort)) {
            return Box::pin(async { Err(problem("injected part failure")) });
        }
        self.inner.put_part(data)
    }
    async fn complete(&mut self) -> Result<PutResult> {
        self.trace.lock().unwrap().completes += 1;
        if self.fault == Some(Fault::Complete) {
            return Err(problem("injected complete failure"));
        }
        let ret = self.inner.complete().await?;
        self.trace.lock().unwrap().active -= 1;
        Ok(ret)
    }
    async fn abort(&mut self) -> Result<()> {
        self.trace.lock().unwrap().aborts += 1;
        if self.fault == Some(Fault::PartAndAbort) {
            return Err(problem("injected abort failure"));
        }
        self.inner.abort().await?;
        self.trace.lock().unwrap().active -= 1;
        Ok(())
    }
}
impl std::fmt::Display for Store {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "ReviewStore")
    }
}
#[async_trait]
impl ObjectStore for Store {
    async fn put_opts(&self, p: &Path, data: PutPayload, o: PutOptions) -> Result<PutResult> {
        self.inner.put_opts(p, data, o).await
    }
    async fn put_multipart_opts(
        &self,
        p: &Path,
        o: PutMultipartOptions,
    ) -> Result<Box<dyn MultipartUpload>> {
        let inner = self.inner.put_multipart_opts(p, o).await?;
        let mut t = self.trace.lock().unwrap();
        let fault = t.paths.is_empty().then_some(self.first);
        t.paths.push(p.clone());
        t.active += 1;
        Ok(Box::new(Session {
            inner,
            trace: self.trace.clone(),
            fault,
            n: 0,
        }))
    }
    async fn get_opts(&self, p: &Path, o: GetOptions) -> Result<GetResult> {
        self.inner.get_opts(p, o).await
    }
    fn delete_stream(
        &self,
        paths: BoxStream<'static, Result<Path>>,
    ) -> BoxStream<'static, Result<Path>> {
        self.inner.delete_stream(paths)
    }
    fn list(&self, p: Option<&Path>) -> BoxStream<'static, Result<ObjectMeta>> {
        self.inner.list(p)
    }
    async fn list_with_delimiter(&self, p: Option<&Path>) -> Result<ListResult> {
        self.inner.list_with_delimiter(p).await
    }
    async fn copy_opts(&self, a: &Path, b: &Path, o: CopyOptions) -> Result<()> {
        self.inner.copy_opts(a, b, o).await
    }
}
fn row(i: usize, payload: usize) -> Record {
    let mut bytes = vec![0u8; payload];
    StdRng::seed_from_u64(i as u64 + 1).fill_bytes(&mut bytes);
    Record {
        time_ns: T + (i / 3) as i64,
        id: i as u128 + 1,
        kind: "http".into(),
        status: 200,
        uri: Some(STANDARD.encode(bytes)),
        trace_id: Some(format!("{:032x}", i + 1)),
        span_id: Some(format!("{:016x}", i + 1)),
        ..Default::default()
    }
}
async fn check(first: Fault, large: bool) {
    let tmp = tempfile::tempdir().unwrap();
    let cfg = Config::new(tmp.path().join("wal"));
    let trace = Shared::default();
    let b = Bucket {
        url: "memory://review".to_owned(),
        prefix: Path::default(),
        store: Arc::new(Store {
            inner: InMemory::new(),
            trace: trace.clone(),
            first,
        }),
    };
    let mut writer = Writer::open(cfg.clone(), b.clone()).unwrap();
    // A full row group over 80 MiB reaches the backpressure branch before shutdown.
    let (count, payload) = if large {
        (65_537usize, 1440)
    } else {
        (3072usize, 4096)
    };
    for block in (0..count).step_by(1024).rev() {
        writer
            .push_all(
                (block..(block + 1024).min(count))
                    .rev()
                    .map(|i| row(i, payload))
                    .collect(),
            )
            .unwrap();
    }
    let pending = writer.pending();
    let err = writer.flush().await.unwrap_err();
    assert_eq!(writer.pending(), pending);
    let objects: Vec<_> = b.store.list(None).try_collect().await.unwrap();
    assert!(objects.is_empty());
    {
        let t = trace.lock().unwrap();
        eprintln!(
            "fault={first:?} large={large} sizes={:?} complete={} abort={} open={} error={err}",
            t.part_sizes, t.completes, t.aborts, t.active
        );
        assert_eq!(t.aborts, 1);
        assert_eq!(t.completes, usize::from(first == Fault::Complete));
        assert!(t.part_sizes.len() >= if large { 8 } else { 2 });
        if first == Fault::PartAndAbort {
            assert_eq!(t.active, 1);
            // the abort's failure is always told. A part failing while the
            // file is written is told too; one failing in the last write,
            // at the file's end, is aborted by object_store itself, whose
            // `WriteMultipart::finish` then returns only the abort's error
            assert!(
                err.contains("injected abort failure"),
                "missing abort error: {err}"
            );
            if large {
                assert!(
                    err.contains("injected part failure"),
                    "missing upload error: {err}"
                );
            }
            return;
        }
        assert_eq!(t.active, 0);
        assert!(err.contains(if first == Fault::Part {
            "injected part failure"
        } else {
            "injected complete failure"
        }));
    }
    drop(writer);
    let mut writer = Writer::open(cfg.clone(), b.clone()).unwrap();
    assert_eq!(writer.pending(), pending);
    let done = writer.flush().await.unwrap();
    assert_eq!((done.files, done.records), (1, count));
    let files: Vec<_> = b.store.list(None).try_collect().await.unwrap();
    assert_eq!(files.len(), 1);
    assert_eq!(files[0].size as usize, done.bytes);
    let data = b
        .store
        .get(&files[0].location)
        .await
        .unwrap()
        .bytes()
        .await
        .unwrap();
    let actual = parquet::decode(data).unwrap();
    assert_eq!(actual.len(), count);
    for (i, r) in actual.iter().enumerate() {
        assert_eq!(r, &row(i, payload));
    }
    drop(writer);
    assert_eq!(Writer::open(cfg, b).unwrap().pending(), (0, 0));
    let t = trace.lock().unwrap();
    assert_eq!(t.active, 0);
    assert_eq!(t.paths.len(), 2);
    assert_eq!(t.paths[0], t.paths[1]);
    eprintln!(
        "retry records={count} bytes={} same path, complete contents, no pending WAL",
        done.bytes
    );
}
#[tokio::test]
async fn failed_part_is_aborted_and_replayed() {
    check(Fault::Part, false).await;
}
#[tokio::test]
async fn failed_completion_is_aborted_and_replayed() {
    check(Fault::Complete, false).await;
}
#[tokio::test]
#[ignore = "large multipart file, run separately"]
async fn failed_part_before_shutdown_is_aborted_and_replayed() {
    check(Fault::Part, true).await;
}
/// The guard of the abort's error being told: a file of 90 MiB, whose
/// part fails while it is being written.
#[tokio::test]
async fn failed_abort_before_shutdown_is_reported() {
    check(Fault::PartAndAbort, true).await;
}
/// As `failed_abort_before_shutdown_is_reported`, on a file small enough
/// to run with the others.
#[tokio::test]
async fn failed_abort_is_reported() {
    check(Fault::PartAndAbort, false).await;
}
