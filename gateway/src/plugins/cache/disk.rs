// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! On-disk cache zone, as nginx's `proxy_cache_path` that APISIX's disk
//! strategy uses: one file per key, named by the md5 of the key under
//! `levels` directories (`1:2`: `<path>/c/ab/<md5>`), at most `disk_size`
//! bytes, the least recently used files out first and files unused for a
//! day removed (`inactive=1d`). Files written before a restart are found
//! again.

use super::{now, Entry};
use bytes::Bytes;
use serde::{Deserialize, Serialize};
use std::collections::{BTreeMap, HashMap, HashSet};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::Duration;

const MAGIC: &[u8] = b"FUSEONE-GW-CACHE 1\n";
/// nginx's `inactive` in APISIX's template.
const INACTIVE_SECS: f64 = 86400.0;
/// Bytes of keys zone per key, about nginx's: `memory_size / KEY_BYTES` is
/// how many files the zone keeps (409,600 for 50m), not a bound on memory.
/// The index takes about 190 bytes of heap per file with the default
/// paths (one path shared by its two maps), some 75 MB for a full 50m
/// zone.
const KEY_BYTES: u64 = 128;

/// A stored answer and the Vary it was stored under.
#[derive(Debug, Clone, PartialEq)]
pub struct Cached {
    pub key: String,
    pub entry: Entry,
    /// Lowercase header names the answer varies on, and the signature of
    /// the request's values for them.
    pub vary: Vec<String>,
    pub variant: String,
}

#[derive(Serialize, Deserialize)]
struct Header {
    key: String,
    status: u16,
    headers: Vec<(String, String)>,
    timestamp: f64,
    ttl: f64,
    #[serde(default)]
    vary: Vec<String>,
    #[serde(default)]
    variant: String,
}

pub fn parse_levels(s: &str) -> Option<Vec<usize>> {
    let levels: Vec<usize> = s
        .split(':')
        .map(|l| l.parse().ok().filter(|n| (1..=2).contains(n)))
        .collect::<Option<_>>()?;
    (!levels.is_empty() && levels.len() <= 3).then_some(levels)
}

pub fn md5_hex(s: &str) -> String {
    let d = openssl::hash::hash(openssl::hash::MessageDigest::md5(), s.as_bytes())
        .map(|d| d.to_vec())
        .unwrap_or_default();
    d.iter().map(|b| format!("{b:02x}")).collect()
}

struct Meta {
    size: u64,
    /// Its place in the age order.
    age: Age,
}

/// When a file was last used, and the order of that use among others of
/// the same second: the least recently used first, the earlier among
/// equals.
#[derive(Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
struct Age {
    at: Secs,
    seq: u64,
}

/// Seconds ordered as `f64::total_cmp`.
#[derive(Clone, Copy, PartialEq)]
struct Secs(f64);

impl Eq for Secs {}

impl PartialOrd for Secs {
    fn partial_cmp(&self, other: &Self) -> Option<std::cmp::Ordering> {
        Some(self.cmp(other))
    }
}

impl Ord for Secs {
    fn cmp(&self, other: &Self) -> std::cmp::Ordering {
        self.0.total_cmp(&other.0)
    }
}

/// The files of the zone, kept in age order as they are used: freeing room
/// takes the oldest off the front, never looking at the rest. A path is
/// held once, shared by both maps.
#[derive(Default)]
struct Index {
    files: HashMap<Arc<Path>, Meta>,
    by_age: BTreeMap<Age, Arc<Path>>,
    seq: u64,
    total: u64,
    /// The first look at the disk has begun.
    loading: bool,
    loaded: bool,
    /// Files that left the index while the files on disk were being found:
    /// the scan, which may have seen them, does not bring them back. Before
    /// it begins nothing is kept: it will not see them.
    left_while_loading: HashSet<Arc<Path>>,
    /// Hits, meanwhile, on files the scan has not brought in yet: their
    /// last use, which the scan takes over the file's older mtime.
    hit_while_loading: HashMap<Arc<Path>, Age>,
}

impl Index {
    fn put(&mut self, path: PathBuf, size: u64, last_access: f64) {
        let age = self.next_age(last_access);
        self.place(path, size, age);
    }

    /// The age of a use at `at`, after every use before it.
    fn next_age(&mut self, at: f64) -> Age {
        self.seq += 1;
        Age {
            at: Secs(at),
            seq: self.seq,
        }
    }

    fn place(&mut self, path: PathBuf, size: u64, age: Age) {
        match self.files.get_mut(path.as_path()) {
            Some(m) => {
                let path = self.by_age.remove(&m.age).expect("indexed by age");
                self.total = self.total - m.size + size;
                *m = Meta { size, age };
                self.by_age.insert(age, path);
            }
            None => {
                let path: Arc<Path> = path.into();
                self.total += size;
                self.by_age.insert(age, path.clone());
                self.files.insert(path, Meta { size, age });
            }
        }
    }

    /// A hit: the file moves to the back, with one look-up. Only a file
    /// the index holds: one that left it (evicted, with its delete under
    /// way) is not brought back by a read, so the delete goes ahead and
    /// the limits hold. Files not yet found at start the scan brings in,
    /// with the time of their last hit.
    fn touch(&mut self, path: &Path, at: f64) {
        self.seq += 1;
        let age = Age {
            at: Secs(at),
            seq: self.seq,
        };
        match self.files.get_mut(path) {
            Some(m) => {
                let path = self.by_age.remove(&m.age).expect("indexed by age");
                m.age = age;
                self.by_age.insert(age, path);
            }
            // its place among the other uses, kept for the scan
            None if self.loading && !self.loaded => {
                self.hit_while_loading.insert(path.into(), age);
            }
            None => {}
        }
    }

    /// Which use of `path` the index holds, if any.
    fn version(&self, path: &Path) -> Option<u64> {
        self.files.get(path).map(|m| m.age.seq)
    }

    /// A purge: the file is gone, known to the index or not; the first
    /// look at the disk does not bring it back either.
    fn purged(&mut self, path: &Path) {
        if !self.drop_file(path) && self.scanning() {
            self.left_while_loading.insert(path.into());
        }
    }

    fn drop_file(&mut self, path: &Path) -> bool {
        match self.files.remove_entry(path) {
            Some((path, m)) => {
                self.by_age.remove(&m.age);
                self.total -= m.size;
                self.left(path);
                true
            }
            None => false,
        }
    }

    /// Drops `path` only if the index still holds the use `version`: one
    /// written or used since stays.
    fn drop_version(&mut self, path: &Path, version: u64) {
        if self.version(path) == Some(version) {
            self.drop_file(path);
        }
    }

    fn scanning(&self) -> bool {
        self.loading && !self.loaded
    }

    fn left(&mut self, path: Arc<Path>) {
        if self.scanning() {
            self.left_while_loading.insert(path);
        }
    }

    /// Takes the least recently used file off the index.
    fn pop_oldest(&mut self) -> Option<Arc<Path>> {
        let (_, path) = self.by_age.pop_first()?;
        if let Some(m) = self.files.remove(&path) {
            self.total -= m.size;
        }
        self.left(path.clone());
        Some(path)
    }

    /// Up to `limit` files unused for a day, the oldest first.
    fn expired(&mut self, at: f64, limit: usize) -> Vec<Arc<Path>> {
        let mut out = Vec::new();
        while out.len() < limit {
            match self.by_age.first_key_value() {
                Some((age, _)) if at - age.at.0 > INACTIVE_SECS => {
                    out.extend(self.pop_oldest());
                }
                _ => break,
            }
        }
        out
    }

    /// Files to delete: unused for a day, then the least recently used
    /// while over the limits.
    #[cfg(test)]
    fn evictions(&mut self, max_size: u64, max_keys: usize, at: f64) -> Vec<Arc<Path>> {
        self.evict_some(max_size, max_keys, at, usize::MAX, usize::MAX)
    }

    /// At most `unused` files unused for a day, then the least recently
    /// used while over the limits, at most `limit` in all.
    fn evict_some(
        &mut self,
        max_size: u64,
        max_keys: usize,
        at: f64,
        unused: usize,
        limit: usize,
    ) -> Vec<Arc<Path>> {
        let mut out = self.expired(at, unused.min(limit));
        while out.len() < limit && (self.total > max_size || self.files.len() > max_keys) {
            match self.pop_oldest() {
                Some(p) => out.push(p),
                None => break,
            }
        }
        out
    }

    /// Files found on disk, unless the index has them or let them go
    /// meanwhile.
    fn found(&mut self, files: impl Iterator<Item = (PathBuf, u64, f64)>) {
        for (p, size, at) in files {
            if !self.files.contains_key(p.as_path())
                && !self.left_while_loading.contains(p.as_path())
            {
                match self.hit_while_loading.get(p.as_path()) {
                    // hit after it was last written: the hit's place
                    Some(&hit) if hit.at.0 >= at => self.place(p, size, hit),
                    _ => self.put(p, size, at),
                }
            }
        }
    }
}

/// Files the hourly sweep, or the first look at the disk, handles under
/// one hold of the lock, so a hit or a write waits for a batch, not for
/// all of them.
const SWEEP_BATCH: usize = 1024;
/// Unused files a write takes with it: the sweep does the rest. The
/// limits hold after every write all the same.
const WRITE_EXPIRES: usize = 64;
/// Locks that order the writes and deletes of a file (by its path).
const PUBLISH_SHARDS: usize = 64;

/// Orders, for one file, the publishing of a write with its index entry,
/// and the delete of an evicted file with a write of it that came after.
struct Publish(Box<[tokio::sync::Mutex<()>]>);

impl Publish {
    fn new() -> Self {
        Publish(
            (0..PUBLISH_SHARDS)
                .map(|_| tokio::sync::Mutex::new(()))
                .collect(),
        )
    }

    fn of(&self, path: &Path) -> &tokio::sync::Mutex<()> {
        use std::hash::{BuildHasher, BuildHasherDefault};
        let h = BuildHasherDefault::<std::collections::hash_map::DefaultHasher>::default()
            .hash_one(path);
        &self.0[h as usize % self.0.len()]
    }
}

fn lock_index(index: &Mutex<Index>) -> std::sync::MutexGuard<'_, Index> {
    index.lock().unwrap_or_else(|e| e.into_inner())
}

/// Deletes evicted files, but not one written again since it left the
/// index.
async fn delete(index: &Mutex<Index>, publish: &Publish, gone: Vec<Arc<Path>>) {
    for p in gone {
        let _order = publish.of(&p).lock().await;
        if lock_index(index).files.contains_key(&p) {
            continue;
        }
        let _ = tokio::fs::remove_file(&*p).await;
    }
}

pub struct Store {
    root: PathBuf,
    levels: Vec<usize>,
    max_size: u64,
    max_keys: usize,
    index: Arc<Mutex<Index>>,
    publish: Arc<Publish>,
    manager: OnceLock<()>,
    /// Keys whose answer is being written: writers, and whether a purge
    /// came meanwhile.
    pending: Mutex<std::collections::HashMap<String, (usize, bool)>>,
    /// Woken each time a pending write ends.
    settled: tokio::sync::Notify,
}

impl Store {
    pub fn new(root: PathBuf, levels: Vec<usize>, max_size: u64, memory: u64) -> Self {
        Store {
            root,
            levels,
            max_size,
            max_keys: (memory / KEY_BYTES).max(1) as usize,
            index: Arc::default(),
            publish: Arc::new(Publish::new()),
            manager: OnceLock::new(),
            pending: Mutex::default(),
            settled: tokio::sync::Notify::new(),
        }
    }

    /// The file of a key (APISIX's `generate_cache_filename`).
    pub fn path(&self, key: &str) -> PathBuf {
        let md5 = md5_hex(key);
        let mut p = self.root.clone();
        let mut end = md5.len();
        for l in &self.levels {
            p.push(&md5[end - l..end]);
            end -= l;
        }
        p.push(&md5);
        p
    }

    fn lock(&self) -> std::sync::MutexGuard<'_, Index> {
        lock_index(&self.index)
    }

    /// Indexes the files already on disk and starts the hourly sweep of
    /// unused ones, once (needs a Tokio runtime).
    fn start(&self) {
        self.manager.get_or_init(|| {
            let Ok(rt) = tokio::runtime::Handle::try_current() else {
                return;
            };
            self.lock().loading = true;
            let root = self.root.clone();
            let index = self.index.clone();
            let publish = self.publish.clone();
            let (max_size, max_keys) = (self.max_size, self.max_keys);
            rt.spawn(async move {
                let found = tokio::task::spawn_blocking(move || scan(&root))
                    .await
                    .unwrap_or_default();
                // room for all at once, not grown (and rehashed) in a batch
                lock_index(&index).files.reserve(found.len());
                let mut found = found.into_iter().peekable();
                while found.peek().is_some() {
                    lock_index(&index).found(found.by_ref().take(SWEEP_BATCH));
                    tokio::task::yield_now().await;
                }
                // what was there, with what came meanwhile, may not fit:
                // the limits again, in batches, before the load ends (so
                // what leaves meanwhile is still kept from the scan)
                loop {
                    let gone = lock_index(&index).evict_some(
                        max_size,
                        max_keys,
                        now(),
                        SWEEP_BATCH,
                        SWEEP_BATCH,
                    );
                    let done = gone.len() < SWEEP_BATCH;
                    delete(&index, &publish, gone).await;
                    if done {
                        break;
                    }
                }
                let mut i = lock_index(&index);
                i.loaded = true;
                i.left_while_loading = HashSet::new();
                i.hit_while_loading = HashMap::new();
            });
            let index = Arc::downgrade(&self.index);
            let publish = self.publish.clone();
            rt.spawn(async move {
                let mut tick = tokio::time::interval(std::time::Duration::from_secs(3600));
                tick.tick().await;
                loop {
                    tick.tick().await;
                    loop {
                        let Some(index) = index.upgrade() else { return };
                        let gone = lock_index(&index).evict_some(
                            max_size,
                            max_keys,
                            now(),
                            SWEEP_BATCH,
                            SWEEP_BATCH,
                        );
                        let done = gone.len() < SWEEP_BATCH;
                        delete(&index, &publish, gone).await;
                        drop(index);
                        if done {
                            break;
                        }
                    }
                }
            });
        });
    }

    /// The answer stored under `key`, expired or not.
    pub async fn read(&self, key: &str) -> Option<Cached> {
        self.start();
        let path = self.path(key);
        let seen = self.lock().version(&path);
        let raw = match tokio::fs::read(&path).await {
            Ok(raw) => raw,
            Err(e) => {
                // gone under the index (deleted by hand): its bytes no
                // longer count, unless it was written again meanwhile
                if let (Some(seen), std::io::ErrorKind::NotFound) = (seen, e.kind()) {
                    self.lock().drop_version(&path, seen);
                }
                return None;
            }
        };
        let cached = decode(&raw).filter(|c| c.key == key);
        if cached.is_some() {
            self.lock().touch(&path, now());
        }
        cached
    }

    pub async fn write(&self, c: &Cached) -> std::io::Result<()> {
        self.start();
        let path = self.path(&c.key);
        let raw = encode(c);
        if let Some(dir) = path.parent() {
            tokio::fs::create_dir_all(dir).await?;
        }
        let tmp = path.with_extension(format!("tmp{}", rand::random::<u32>()));
        tokio::fs::write(&tmp, &raw).await?;
        // the file in place and its entry, as one step for this file
        let order = self.publish.of(&path).lock().await;
        if let Err(e) = tokio::fs::rename(&tmp, &path).await {
            drop(order);
            let _ = tokio::fs::remove_file(&tmp).await;
            return Err(e);
        }
        let gone = {
            let mut i = self.lock();
            i.put(path, raw.len() as u64, now());
            i.evict_some(
                self.max_size,
                self.max_keys,
                now(),
                WRITE_EXPIRES,
                usize::MAX,
            )
        };
        drop(order);
        delete(&self.index, &self.publish, gone).await;
        Ok(())
    }

    /// Waits, up to `limit`, while an answer to `key` is being written:
    /// nginx has the file in place when the answer ends, so the request
    /// after it finds the file; here it lands a little after.
    pub async fn settle(&self, key: &str, limit: Duration) {
        let deadline = tokio::time::Instant::now() + limit;
        loop {
            let woken = self.settled.notified();
            tokio::pin!(woken);
            // registered before looking, so a write ending in between wakes it
            woken.as_mut().enable();
            if !self.is_pending(key) {
                return;
            }
            if tokio::time::timeout_at(deadline, woken).await.is_err() {
                return;
            }
        }
    }

    /// Whether any announced write is still under way.
    #[cfg(test)]
    pub(super) fn writing(&self) -> bool {
        !self
            .pending
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .is_empty()
    }

    pub(super) fn is_pending(&self, key: &str) -> bool {
        let pending = self.pending.lock().unwrap_or_else(|e| e.into_inner());
        pending.contains_key(key)
    }

    /// Ends a write announced by `begin_write(key)`; whether a purge came
    /// meanwhile.
    fn end_write(&self, key: &str) -> bool {
        let purged = {
            let mut pending = self.pending.lock().unwrap_or_else(|e| e.into_inner());
            match pending.get_mut(key) {
                Some((writers, purged)) => {
                    *writers -= 1;
                    let was = *purged;
                    if *writers == 0 {
                        pending.remove(key);
                    }
                    was
                }
                None => false,
            }
        };
        self.settled.notify_waiters();
        purged
    }

    /// A write announced by `begin_write(key)` that will not happen.
    pub fn abandon_write(&self, key: &str) {
        self.end_write(key);
    }

    /// Marks `key` as being written, before the request ends: a purge
    /// from then on reaches the answer, and a read waits for it (see
    /// `settle`). nginx has the file in place by then; here it is written
    /// after.
    pub fn begin_write(&self, key: &str) {
        let mut pending = self.pending.lock().unwrap_or_else(|e| e.into_inner());
        pending.entry(key.to_string()).or_insert((0, false)).0 += 1;
    }

    /// Writes an answer announced by `begin_write(key)` (stored under
    /// `c.key`, a variant's key maybe), and drops it if purged meanwhile.
    pub async fn write_pending(&self, key: &str, c: &Cached) -> std::io::Result<()> {
        let written = self.write(c).await;
        if self.end_write(key) {
            self.remove_file(&c.key).await;
        }
        written
    }

    /// Deletes the file of `key`, or the answer being written to it; false
    /// when there was neither.
    pub async fn remove(&self, key: &str) -> bool {
        let pending = {
            let mut pending = self.pending.lock().unwrap_or_else(|e| e.into_inner());
            pending
                .get_mut(key)
                .map(|(_, purged)| *purged = true)
                .is_some()
        };
        self.remove_file(key).await || pending
    }

    async fn remove_file(&self, key: &str) -> bool {
        let path = self.path(key);
        let _order = self.publish.of(&path).lock().await;
        self.lock().purged(&path);
        let removed = tokio::fs::remove_file(&path).await.is_ok();
        // the scan may have begun, seen the file and brought it in while
        // it was being deleted: no write can have (this file's order is
        // held), so whatever the index has of it now is stale
        self.lock().purged(&path);
        removed
    }

    #[cfg(test)]
    fn total(&self) -> u64 {
        self.lock().total
    }
}

fn encode(c: &Cached) -> Vec<u8> {
    let h = Header {
        key: c.key.clone(),
        status: c.entry.status,
        headers: c.entry.headers.clone(),
        timestamp: c.entry.timestamp,
        ttl: c.entry.ttl,
        vary: c.vary.clone(),
        variant: c.variant.clone(),
    };
    let mut out = MAGIC.to_vec();
    out.extend_from_slice(&serde_json::to_vec(&h).unwrap_or_default());
    out.push(b'\n');
    out.extend_from_slice(&c.entry.body);
    out
}

fn decode(raw: &[u8]) -> Option<Cached> {
    let rest = raw.strip_prefix(MAGIC)?;
    let nl = rest.iter().position(|b| *b == b'\n')?;
    let h: Header = serde_json::from_slice(&rest[..nl]).ok()?;
    Some(Cached {
        key: h.key,
        entry: Entry {
            status: h.status,
            headers: h.headers,
            body: Bytes::copy_from_slice(&rest[nl + 1..]),
            ttl: h.ttl,
            timestamp: h.timestamp,
        },
        vary: h.vary,
        variant: h.variant,
    })
}

/// Cache files under `root`: path, size and last modification.
fn scan(root: &Path) -> Vec<(PathBuf, u64, f64)> {
    let mut out = Vec::new();
    let mut dirs = vec![root.to_path_buf()];
    while let Some(d) = dirs.pop() {
        let Ok(rd) = std::fs::read_dir(&d) else {
            continue;
        };
        for e in rd.flatten() {
            let Ok(meta) = e.metadata() else { continue };
            let p = e.path();
            if meta.is_dir() {
                dirs.push(p);
            } else if p.extension().is_none() {
                let at = meta
                    .modified()
                    .ok()
                    .and_then(|t| t.duration_since(std::time::UNIX_EPOCH).ok())
                    .map_or(0.0, |d| d.as_secs_f64());
                out.push((p, meta.len(), at));
            }
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::plugins::testutil::block_on;

    fn paths(p: &[&str]) -> Vec<Arc<Path>> {
        p.iter().map(|p| Arc::from(Path::new(p))).collect()
    }

    fn dir(name: &str) -> PathBuf {
        let d = std::env::temp_dir().join(format!(
            "fogw-disk-{name}-{}-{}",
            std::process::id(),
            rand::random::<u32>()
        ));
        let _ = std::fs::remove_dir_all(&d);
        d
    }

    fn cached(key: &str, body: &str) -> Cached {
        Cached {
            key: key.into(),
            entry: Entry {
                status: 200,
                headers: vec![("content-type".into(), "text/plain".into())],
                body: Bytes::copy_from_slice(body.as_bytes()),
                ttl: 10.0,
                timestamp: 1000.5,
            },
            vary: vec!["accept".into()],
            variant: "sig".into(),
        }
    }

    #[test]
    fn files_are_named_as_apisix_names_them() {
        let s = Store::new("/c".into(), vec![1, 2], 1 << 20, 1 << 20);
        let md5 = md5_hex("localhost/a");
        let p = s.path("localhost/a");
        assert_eq!(
            p,
            PathBuf::from(format!("/c/{}/{}/{md5}", &md5[31..], &md5[29..31]))
        );
        assert_eq!(parse_levels("1:2"), Some(vec![1, 2]));
        assert_eq!(parse_levels("3"), None);
        assert_eq!(parse_levels("1:2:2:1"), None);
    }

    #[test]
    fn keeps_answers_across_instances_and_forgets_removed_ones() {
        let root = dir("keep");
        let c = cached("host/a", "hello\nworld");
        block_on(async {
            let s = Store::new(root.clone(), vec![1, 2], 1 << 20, 1 << 20);
            assert!(s.read("host/a").await.is_none());
            s.write(&c).await.unwrap();
            assert_eq!(s.read("host/a").await, Some(c.clone()));
            // a new process finds the file
            let again = Store::new(root.clone(), vec![1, 2], 1 << 20, 1 << 20);
            assert_eq!(again.read("host/a").await, Some(c.clone()));
            assert!(again.remove("host/a").await);
            assert!(!again.remove("host/a").await);
            assert!(again.read("host/a").await.is_none());
        });
        let _ = std::fs::remove_dir_all(root);
    }

    /// nginx has the file in place before the request ends; here it is
    /// written afterwards, so a PURGE can come first: it finds the write
    /// pending, and the file is dropped once written.
    #[test]
    fn a_purge_before_the_write_lands_removes_it() {
        let root = dir("pending");
        let c = cached("host/p", "soon");
        block_on(async {
            let s = Store::new(root.clone(), vec![1, 2], 1 << 20, 1 << 20);
            s.begin_write("host/p");
            assert!(s.remove("host/p").await, "a pending write counts as stored");
            s.write_pending("host/p", &c).await.unwrap();
            assert!(s.read("host/p").await.is_none());
            assert!(!s.remove("host/p").await);
            // not purged: kept
            s.begin_write("host/p");
            s.write_pending("host/p", &c).await.unwrap();
            assert_eq!(s.read("host/p").await, Some(c.clone()));
            assert!(!s.remove("host/q").await);
        });
        let _ = std::fs::remove_dir_all(root);
    }

    /// nginx has the file in place when the answer ends: a request that
    /// comes next finds it, though here the write lands a little later.
    #[test]
    fn a_read_waits_for_a_write_under_way() {
        let root = dir("settle");
        let c = cached("host/s", "late");
        block_on(async {
            let s = Arc::new(Store::new(root.clone(), vec![1, 2], 1 << 20, 1 << 20));
            s.begin_write("host/s");
            let (w, late) = (s.clone(), c.clone());
            tokio::spawn(async move {
                tokio::time::sleep(Duration::from_millis(200)).await;
                w.write_pending("host/s", &late).await.unwrap();
            });
            let started = std::time::Instant::now();
            s.settle("host/s", Duration::from_secs(2)).await;
            assert_eq!(s.read("host/s").await, Some(c.clone()));
            assert!(started.elapsed() < Duration::from_secs(1));

            // nothing under way: no wait; one that never ends: up to the limit
            let started = std::time::Instant::now();
            s.settle("host/none", Duration::from_secs(2)).await;
            assert!(started.elapsed() < Duration::from_millis(50));
            s.begin_write("host/stuck");
            let started = std::time::Instant::now();
            s.settle("host/stuck", Duration::from_millis(300)).await;
            let took = started.elapsed();
            assert!(
                took >= Duration::from_millis(290) && took < Duration::from_secs(1),
                "{took:?}"
            );
        });
        let _ = std::fs::remove_dir_all(root);
    }

    #[test]
    fn the_oldest_files_go_when_the_zone_is_full() {
        let root = dir("evict");
        block_on(async {
            let one = encode(&cached("k0", &"x".repeat(1000))).len() as u64;
            let s = Store::new(root.clone(), vec![1], one * 2, 1 << 20);
            for k in ["k1", "k2", "k3"] {
                s.write(&cached(k, &"x".repeat(1000))).await.unwrap();
                tokio::time::sleep(std::time::Duration::from_millis(2)).await;
            }
            assert!(s.read("k1").await.is_none());
            assert!(s.read("k2").await.is_some());
            assert!(s.read("k3").await.is_some());
            assert!(s.total() <= one * 2);
        });
        let _ = std::fs::remove_dir_all(root);
    }

    #[test]
    fn unused_files_go_after_a_day() {
        let mut i = Index::default();
        i.put("/a".into(), 10, 0.0);
        i.put("/b".into(), 10, INACTIVE_SECS);
        assert_eq!(
            i.evictions(1 << 20, 100, INACTIVE_SECS + 1.0),
            paths(&["/a"])
        );
        assert_eq!(i.total, 10);
        // too many keys: the least recently used goes
        i.put("/c".into(), 10, INACTIVE_SECS + 1.0);
        assert_eq!(i.evictions(1 << 20, 1, INACTIVE_SECS + 1.0), paths(&["/b"]));
    }

    #[test]
    fn ties_go_in_the_order_they_were_used() {
        let mut i = Index::default();
        for p in ["/a", "/b", "/c"] {
            i.put(p.into(), 10, 5.0);
        }
        // /a used again at the same second: now the most recent of the three
        i.put("/a".into(), 10, 5.0);
        assert_eq!(i.evictions(1 << 20, 1, 5.0), paths(&["/b", "/c"]));
        assert_eq!((i.files.len(), i.total), (1, 10));
    }

    #[test]
    fn a_used_file_moves_to_the_back() {
        let mut i = Index::default();
        i.put("/a".into(), 10, 1.0);
        i.put("/b".into(), 10, 2.0);
        i.put("/a".into(), 30, 3.0);
        assert_eq!(i.total, 40);
        assert_eq!(i.evictions(30, 100, 3.0), paths(&["/b"]));
        assert!(i.drop_file(Path::new("/a")));
        assert_eq!((i.files.len(), i.total), (0, 0));
        assert!(i.evictions(0, 0, 3.0).is_empty());
    }

    #[test]
    fn the_sweep_takes_unused_files_in_batches() {
        let mut i = Index::default();
        for n in 0..10 {
            i.put(format!("/old{n}").into(), 1, n as f64);
        }
        i.put("/new".into(), 1, INACTIVE_SECS + 50.0);
        let at = INACTIVE_SECS + 100.0;
        let first = i.expired(at, 4);
        assert_eq!(
            first,
            (0..4)
                .map(|n| Arc::from(Path::new(&format!("/old{n}"))))
                .collect::<Vec<Arc<Path>>>()
        );
        assert_eq!(i.expired(at, 4).len(), 4);
        assert_eq!(i.expired(at, 4).len(), 2);
        assert!(i.expired(at, 4).is_empty());
        assert_eq!((i.files.len(), i.total), (1, 1));
    }

    /// The order files went in before the index kept it: all of them
    /// sorted by last use, the earlier used first among equals.
    #[test]
    fn evicts_what_a_full_sort_would() {
        let mut i = Index::default();
        // the model: path -> (last use, order of use, size)
        let mut model: HashMap<PathBuf, (f64, u64, u64)> = HashMap::new();
        let mut seq = 0;
        let mut rng = 7u64;
        let mut next = |m: u64| {
            rng ^= rng << 13;
            rng ^= rng >> 7;
            rng ^= rng << 17;
            rng % m
        };
        for step in 0..20_000u64 {
            let p = PathBuf::from(format!("/k{}", next(300)));
            match next(10) {
                0 => {
                    assert_eq!(i.drop_file(&p), model.remove(&p).is_some());
                }
                _ => {
                    let (size, at) = (1 + next(100), (step / 7) as f64 + next(3) as f64);
                    seq += 1;
                    model.insert(p.clone(), (at, seq, size));
                    i.put(p, size, at);
                }
            }
            if step % 50 == 0 {
                let (max_size, max_keys, at) = (
                    2_000 + next(4_000),
                    20 + next(60) as usize,
                    (step / 7) as f64 + INACTIVE_SECS * (next(20) == 0) as u8 as f64,
                );
                let mut by_age: Vec<_> = model
                    .iter()
                    .map(|(p, m)| (m.0, m.1, m.2, p.clone()))
                    .collect();
                by_age.sort_by(|a, b| a.0.total_cmp(&b.0).then(a.1.cmp(&b.1)));
                let mut want = Vec::new();
                let mut total: u64 = by_age.iter().map(|m| m.2).sum();
                let mut keys = by_age.len();
                for (last, _, size, p) in by_age {
                    let unused = at - last > INACTIVE_SECS;
                    if !unused && total <= max_size && keys <= max_keys {
                        break;
                    }
                    total -= size;
                    keys -= 1;
                    model.remove(&p);
                    want.push(Arc::<Path>::from(p));
                }
                assert_eq!(i.evictions(max_size, max_keys, at), want, "step {step}");
                assert_eq!((i.files.len(), i.total), (keys, total));
            }
        }
    }

    #[test]
    fn a_write_takes_few_unused_files_but_keeps_the_limits() {
        let mut i = Index::default();
        for n in 0..1000 {
            i.put(format!("/old{n}").into(), 1, 0.0);
        }
        let at = INACTIVE_SECS + 1.0;
        assert_eq!(
            i.evict_some(u64::MAX, usize::MAX, at, WRITE_EXPIRES, usize::MAX)
                .len(),
            WRITE_EXPIRES
        );
        // over the limit: as many as it takes, unused or not
        assert_eq!(
            i.evict_some(u64::MAX, 10, at, WRITE_EXPIRES, usize::MAX)
                .len(),
            1000 - WRITE_EXPIRES - 10
        );
        assert_eq!(i.files.len(), 10);
    }

    #[test]
    fn the_first_look_at_the_disk_brings_back_nothing_that_left() {
        let mut i = Index {
            loading: true,
            ..Index::default()
        };
        i.put("/purged".into(), 5, 1.0);
        i.put("/evicted".into(), 5, 0.5);
        i.put("/rewritten".into(), 7, 2.0);
        i.drop_file(Path::new("/purged"));
        assert_eq!(i.evictions(u64::MAX, 1, 2.0), paths(&["/evicted"]));
        i.found(
            [
                ("/purged", 5),
                ("/evicted", 5),
                ("/rewritten", 3),
                ("/old", 4),
            ]
            .into_iter()
            .map(|(p, n)| (PathBuf::from(p), n, 0.0)),
        );
        let mut have: Vec<_> = i.files.keys().map(|p| p.to_path_buf()).collect();
        have.sort();
        assert_eq!(
            have,
            vec![PathBuf::from("/old"), PathBuf::from("/rewritten")]
        );
        assert_eq!(i.total, 7 + 4);
    }

    #[test]
    fn a_hit_moves_a_file_back_but_adds_none() {
        let mut i = Index::default();
        i.put("/a".into(), 4247, 1.0);
        i.put("/b".into(), 10, 2.0);
        i.touch(Path::new("/a"), 3.0);
        assert_eq!((i.total, i.files.len()), (4257, 2));
        assert_eq!(i.evictions(u64::MAX, 1, 3.0), paths(&["/b"]));
        // evicted, its delete under way: a read does not bring it back
        i.touch(Path::new("/b"), 4.0);
        assert_eq!((i.total, i.files.len()), (4247, 1));
    }

    #[test]
    fn writes_of_one_key_at_once_leave_one_entry() {
        let root = dir("same");
        block_on(async {
            let s = Arc::new(Store::new(root.clone(), vec![1], 1 << 20, 1 << 20));
            let writes: Vec<_> = (0..32)
                .map(|n| {
                    let s = s.clone();
                    tokio::spawn(async move { s.write(&cached("k", &"x".repeat(n * 10))).await })
                })
                .collect();
            for w in writes {
                w.await.unwrap().unwrap();
            }
            let on_disk = std::fs::metadata(s.path("k")).unwrap().len();
            let i = s.lock();
            assert_eq!(i.files.len(), 1);
            assert_eq!(i.total, on_disk);
        });
        let _ = std::fs::remove_dir_all(root);
    }

    #[test]
    fn a_file_gone_from_disk_leaves_the_index() {
        let root = dir("gone");
        block_on(async {
            let s = Store::new(root.clone(), vec![1], 1 << 20, 1 << 20);
            s.write(&cached("k", "body")).await.unwrap();
            std::fs::remove_file(s.path("k")).unwrap();
            assert!(s.read("k").await.is_none());
            let keys = s.lock().files.len();
            assert_eq!((keys, s.total()), (0, 0));
        });
        let _ = std::fs::remove_dir_all(root);
    }

    /// The zone full at `FUSEONE_GW_BENCH_KEYS` keys (100k by default): one
    /// writer stores new answers, each pushing the oldest out, while three
    /// readers hit one answer. Prints writes a second and the hits' p50/p99.
    /// `cargo test --release --lib cache::disk -- --ignored --nocapture`
    #[test]
    #[ignore]
    fn measure_hits_while_the_zone_is_full() {
        let keys: usize = std::env::var("FUSEONE_GW_BENCH_KEYS")
            .ok()
            .and_then(|v| v.parse().ok())
            .unwrap_or(100_000);
        let root = dir("bench");
        let rt = tokio::runtime::Builder::new_multi_thread()
            .worker_threads(4)
            .enable_all()
            .build()
            .unwrap();
        rt.block_on(async {
            let s = Arc::new(Store::new(
                root.clone(),
                vec![1, 2],
                u64::MAX,
                keys as u64 * KEY_BYTES,
            ));
            s.write(&cached("hot", "hello")).await.unwrap();
            {
                // used in the last minute, the oldest first out
                let (mut i, t0) = (s.lock(), now() - 60.0);
                for n in 0..keys {
                    i.put(
                        root.join(format!("gone/{n:032}")),
                        1024,
                        t0 + n as f64 / keys as f64,
                    );
                }
            }
            let stop = Arc::new(std::sync::atomic::AtomicBool::new(false));
            let writer = {
                let (s, stop) = (s.clone(), stop.clone());
                tokio::spawn(async move {
                    let mut n = 0u64;
                    while !stop.load(std::sync::atomic::Ordering::Relaxed) {
                        s.write(&cached(&format!("new{n}"), "x")).await.unwrap();
                        n += 1;
                    }
                    n
                })
            };
            let readers: Vec<_> = (0..3)
                .map(|_| {
                    let (s, stop) = (s.clone(), stop.clone());
                    tokio::spawn(async move {
                        let mut took = Vec::new();
                        while !stop.load(std::sync::atomic::Ordering::Relaxed) {
                            let t = std::time::Instant::now();
                            assert!(s.read("hot").await.is_some());
                            took.push(t.elapsed().as_micros() as u64);
                        }
                        took
                    })
                })
                .collect();
            let secs = 3.0;
            tokio::time::sleep(Duration::from_secs_f64(secs)).await;
            stop.store(true, std::sync::atomic::Ordering::Relaxed);
            let writes = writer.await.unwrap();
            let mut took = Vec::new();
            for r in readers {
                took.extend(r.await.unwrap());
            }
            took.sort_unstable();
            let q = |f: f64| took[((took.len() - 1) as f64 * f) as usize];
            println!(
                "keys {keys}: {:.0} writes/s, {} hits, p50 {} us, p99 {} us, max {} us",
                writes as f64 / secs,
                took.len(),
                q(0.5),
                q(0.99),
                took[took.len() - 1]
            );
        });
        let _ = std::fs::remove_dir_all(root);
    }

    #[test]
    fn a_damaged_file_is_a_miss() {
        assert!(decode(b"garbage").is_none());
        let mut raw = encode(&cached("k", "body"));
        assert!(decode(&raw).is_some());
        raw.truncate(MAGIC.len() + 4);
        assert!(decode(&raw).is_none());
    }

    // Delay the continuation after the filesystem operation has finished.
    async fn advance_one_io<F: std::future::Future>(mut f: std::pin::Pin<&mut F>) {
        use std::task::{Context, Waker};
        let (go, wait) = std::sync::mpsc::channel::<()>();
        let (started, ready) = tokio::sync::oneshot::channel::<()>();
        let gate = tokio::task::spawn_blocking(move || {
            started.send(()).unwrap();
            wait.recv().unwrap();
        });
        ready.await.unwrap();
        let pending = f
            .as_mut()
            .poll(&mut Context::from_waker(Waker::noop()))
            .is_pending();
        go.send(()).unwrap();
        gate.await.unwrap();
        assert!(pending, "expected an asynchronous file operation");
        tokio::task::spawn_blocking(|| ()).await.unwrap();
    }

    #[test]
    fn review_delayed_miss_does_not_drop_fresh_file() {
        let root = dir("delayed-miss");
        let rt = tokio::runtime::Builder::new_current_thread()
            .max_blocking_threads(1)
            .enable_all()
            .build()
            .unwrap();
        let result = rt.block_on(async {
            let s = Store::new(root.clone(), vec![1], 200, KEY_BYTES);
            s.start();
            while !s.lock().loaded { tokio::task::yield_now().await; }
            let mut miss = Box::pin(s.read("a"));
            advance_one_io(miss.as_mut()).await;
            s.begin_write("a");
            s.write_pending("a", &cached("a", "fresh")).await.unwrap();
            let before = s.total();
            assert_eq!(before, std::fs::metadata(s.path("a")).unwrap().len());
            assert!(miss.await.is_none());
            let after = s.total();
            // Keep A and B on distinct millisecond ticks on the baseline.
            tokio::time::sleep(Duration::from_millis(5)).await;
            s.write(&cached("b", "next")).await.unwrap();
            let files = scan(&root);
            let disk_bytes: u64 = files.iter().map(|e| e.1).sum();
            let keys = s.lock().files.len();
            println!("delayed miss: before={before} after={after} keys={} tracked={} disk_files={} disk_bytes={disk_bytes}", keys, s.total(), files.len());
            (before,after,files.len(),s.total(),disk_bytes,s.path("a").exists())
        });
        let _ = std::fs::remove_dir_all(root);
        let (before, after, n, tracked, disk, has_old) = result;
        assert_eq!((after, n, tracked, has_old), (before, 1, disk, false));
    }

    #[test]
    fn review_out_of_order_write_completion() {
        let root = dir("write-order");
        let rt = tokio::runtime::Builder::new_current_thread()
            .max_blocking_threads(1)
            .enable_all()
            .build()
            .unwrap();
        let (indexed, actual) = rt.block_on(async {
            let s = Store::new(root.clone(), vec![1], 1 << 20, KEY_BYTES);
            s.start();
            while !s.lock().loaded {
                tokio::task::yield_now().await;
            }
            let a = cached("a", "x");
            let mut first = Box::pin(s.write(&a));
            for _ in 0..6 {
                advance_one_io(first.as_mut()).await;
                if s.path("a").exists() {
                    break;
                }
            }
            assert!(s.path("a").exists());
            // the second write of the file waits for the first to be
            // indexed: it may not publish while the first is paused
            let big = cached("a", &"y".repeat(4097));
            let mut second = Box::pin(s.write(&big));
            for _ in 0..20 {
                let polled = std::future::Future::poll(
                    second.as_mut(),
                    &mut std::task::Context::from_waker(std::task::Waker::noop()),
                );
                assert!(
                    polled.is_pending(),
                    "the second write published while the first was paused"
                );
                tokio::task::spawn_blocking(|| ()).await.unwrap();
            }
            let (one, two) = tokio::join!(first, second);
            one.unwrap();
            two.unwrap();
            assert!(std::fs::metadata(s.path("a")).unwrap().len() > 4097);
            let actual = std::fs::metadata(s.path("a")).unwrap().len();
            let indexed = s.total();
            println!("out of order writes: indexed={indexed} actual={actual}");
            (indexed, actual)
        });
        let _ = std::fs::remove_dir_all(root);
        assert_eq!(indexed, actual);
    }

    fn recheck_eviction(case: &str) {
        let root = dir(case);
        let rt = tokio::runtime::Builder::new_current_thread()
            .max_blocking_threads(1)
            .enable_all()
            .build()
            .unwrap();
        let observed = rt.block_on(async {
            // The paused writer still holds A's publish lock. Rewriting B
            // also evicts C, so both must be able to publish independently of A.
            let s = std::iter::once(root.clone())
                .chain((0..PUBLISH_SHARDS).map(|n| root.join(n.to_string())))
                .map(|p| Store::new(p, vec![1], 320, 2 * KEY_BYTES))
                .find(|s| {
                    let a = s.publish.of(&s.path("a"));
                    case != "rewrite"
                        || ["b", "c"]
                            .iter()
                            .all(|k| !std::ptr::eq(a, s.publish.of(&s.path(k))))
                })
                .expect("independent publish lock for A");
            s.start();
            while !s.lock().loaded {
                tokio::task::yield_now().await;
            }
            s.write(&cached("a", "x")).await.unwrap();
            tokio::time::sleep(Duration::from_millis(4)).await;
            s.write(&cached("b", "y")).await.unwrap();
            tokio::time::sleep(Duration::from_millis(4)).await;
            let mut hit = Box::pin(s.read("b"));
            if case == "early" || case == "late" {
                advance_one_io(hit.as_mut()).await;
            }

            // A and B must both go. Stop after the first unlink.
            let c = cached("c", &"z".repeat(100));
            let mut writer = Box::pin(s.write(&c));
            for _ in 0..7 {
                advance_one_io(writer.as_mut()).await;
                if !s.path("a").exists() {
                    break;
                }
            }
            assert!(!s.path("a").exists() && s.path("b").exists());
            assert!(!s.lock().files.contains_key(s.path("b").as_path()));
            match case {
                "early" | "gap" => {
                    let _ = hit.await;
                    writer.await.unwrap();
                }
                "late" => {
                    writer.await.unwrap();
                    let _ = hit.await;
                }
                "rewrite" => {
                    tokio::time::timeout(Duration::from_secs(5), s.write(&cached("b", "new")))
                        .await
                        .expect("rewrite blocked behind the paused eviction")
                        .unwrap();
                    writer.await.unwrap();
                }
                _ => unreachable!(),
            }
            let files = scan(&root);
            let size = files.iter().map(|v| v.1).sum::<u64>();
            let keys = s.lock().files.len();
            let total = s.total();
            let b = s.path("b").exists();
            println!(
                "{} case={case} keys={keys} tracked={total} files={} disk={size} b={b}",
                module_path!(),
                files.len()
            );
            (keys, total, files.len(), size, b)
        });
        let _ = std::fs::remove_dir_all(root);
        let size = if case == "rewrite" {
            encode(&cached("b", "new")).len()
        } else {
            encode(&cached("c", &"z".repeat(100))).len()
        } as u64;
        assert_eq!(observed, (1, size, 1, size, case == "rewrite"));
    }

    #[test]
    fn recheck_early_hit() {
        recheck_eviction("early");
    }

    #[test]
    fn recheck_hit_in_gap() {
        recheck_eviction("gap");
    }

    #[test]
    fn recheck_hit_after_unlink() {
        recheck_eviction("late");
    }

    #[test]
    fn recheck_actual_rewrite() {
        recheck_eviction("rewrite");
    }

    #[test]
    fn a_hit_during_the_load_keeps_its_age_for_the_scan() {
        let mut i = Index {
            loading: true,
            ..Index::default()
        };
        // not found yet: a hit is remembered, not indexed
        i.touch(Path::new("/a"), 50.0);
        assert!(i.files.is_empty());
        i.found(
            [("/a", 10.0), ("/b", 20.0)]
                .into_iter()
                .map(|(p, at)| (PathBuf::from(p), 1, at)),
        );
        // /b, last used at 20, goes before /a, hit at 50
        assert_eq!(i.evictions(u64::MAX, 1, 50.0), paths(&["/b"]));
        // after the load, a hit on an unknown file keeps nothing
        i.loaded = true;
        i.hit_while_loading.clear();
        i.touch(Path::new("/c"), 60.0);
        assert!(i.hit_while_loading.is_empty());
    }

    /// Purges before the first read or write (which start the look at the
    /// disk) keep nothing: the scan comes after and will not see the files.
    #[test]
    fn purges_before_the_disk_is_looked_at_keep_nothing() {
        let root = dir("purge-early");
        let s = Store::new(root.clone(), vec![1], 320, 2 * KEY_BYTES);
        block_on(async {
            for n in 0..100 {
                s.remove(&format!("k{n}")).await;
            }
        });
        assert!(s.lock().left_while_loading.is_empty());
        // the first read begins the look, and purges from then on count
        block_on(async {
            assert!(s.read("k0").await.is_none());
            assert!(s.lock().loading);
        });
        let _ = std::fs::remove_dir_all(root);
    }

    #[test]
    fn recheck_purge_before_first_batch() {
        let root = dir("first-batch");
        let s = Store::new(root.clone(), vec![1], 320, 2 * KEY_BYTES);
        let p = s.path("a");
        std::fs::create_dir_all(p.parent().unwrap()).unwrap();
        std::fs::write(&p, encode(&cached("a", "x"))).unwrap();
        // the first look at the disk begun, as start() marks it
        s.lock().loading = true;
        let snapshot = scan(&root);
        assert_eq!(snapshot.len(), 1);
        assert!(block_on(s.remove("a")));
        s.lock().found(snapshot.into_iter());
        let size = s.total();
        let keys = s.lock().files.len();
        let files = scan(&root).len();
        println!(
            "{} case=purge keys={keys} tracked={size} files={files}",
            module_path!()
        );
        let _ = std::fs::remove_dir_all(root);
        assert_eq!((keys, size, files), (0, 0, 0));
    }

    #[test]
    fn recheck_missing_indexed_entry_rewritten() {
        let root = dir("miss-indexed");
        let rt = tokio::runtime::Builder::new_current_thread()
            .max_blocking_threads(1)
            .enable_all()
            .build()
            .unwrap();
        let result = rt.block_on(async {
            let s = Store::new(root.clone(), vec![1], 320, 2 * KEY_BYTES);
            s.start();
            while !s.lock().loaded {
                tokio::task::yield_now().await;
            }
            s.write(&cached("a", "x")).await.unwrap();
            std::fs::remove_file(s.path("a")).unwrap();
            let mut miss = Box::pin(s.read("a"));
            advance_one_io(miss.as_mut()).await;
            s.write(&cached("a", "new")).await.unwrap();
            assert!(miss.await.is_none());
            let size = std::fs::metadata(s.path("a")).unwrap().len();
            println!(
                "{} case=indexed-miss tracked={} disk={size}",
                module_path!(),
                s.total()
            );
            (s.total(), size)
        });
        let _ = std::fs::remove_dir_all(root);
        assert_eq!(result.0, result.1);
    }
}

#[cfg(test)]
mod gw64_extra {
    use super::*;
    use std::future::Future;
    use std::sync::mpsc;
    use std::task::{Context, Waker};

    fn runtime() -> tokio::runtime::Runtime {
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .max_blocking_threads(1)
            .build()
            .unwrap()
    }

    fn sample(key: &str) -> Cached {
        Cached {
            key: key.into(),
            entry: Entry {
                status: 200,
                headers: vec![],
                body: Bytes::from_static(b"x"),
                timestamp: 1000.5,
                ttl: 10.0,
            },
            vary: vec![],
            variant: String::new(),
        }
    }

    fn new_store(root: &Path) -> Store {
        let s = Store::new(root.to_owned(), vec![1], 1024, 2 * KEY_BYTES);
        let p = s.path("a");
        std::fs::create_dir_all(p.parent().unwrap()).unwrap();
        std::fs::write(&p, encode(&sample("a"))).unwrap();
        s
    }

    async fn wait_loaded(s: &Store) {
        tokio::time::timeout(Duration::from_secs(5), async {
            while !s.lock().loaded {
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();
    }

    #[test]
    fn purge_starts_before_load_and_unlinks_after_load() {
        let root = tempfile::tempdir().unwrap();
        let s = new_store(root.path());
        let purge_rt = runtime();
        let read_rt = runtime();
        let (started, ready) = mpsc::channel();
        let (release, wait) = mpsc::channel();
        let gate = purge_rt.spawn_blocking(move || {
            started.send(()).unwrap();
            wait.recv_timeout(Duration::from_secs(15)).unwrap();
        });
        ready.recv_timeout(Duration::from_secs(5)).unwrap();
        let mut purge = Box::pin(s.remove("a"));
        purge_rt.block_on(async {
            assert!(purge
                .as_mut()
                .poll(&mut Context::from_waker(Waker::noop()))
                .is_pending());
        });
        assert!(!s.lock().loading);
        assert!(s.path("a").exists());
        read_rt.block_on(async {
            assert!(s.read("unrelated").await.is_none());
            wait_loaded(&s).await;
        });
        let seen = s.total();
        release.send(()).unwrap();
        purge_rt.block_on(gate).unwrap();
        assert!(purge_rt.block_on(purge));
        let files = scan(root.path());
        let disk: u64 = files.iter().map(|v| v.1).sum();
        let keys = s.lock().files.len();
        eprintln!(
            "overlap: scanned={seen} keys={keys} tracked={} files={} disk={disk}",
            s.total(),
            files.len()
        );
        assert_eq!((keys, s.total(), files.len(), disk), (0, 0, 0, 0));
    }

    #[test]
    fn purge_finished_before_real_load() {
        let root = tempfile::tempdir().unwrap();
        let s = new_store(root.path());
        runtime().block_on(async {
            assert!(s.remove("a").await);
            for n in 0..100 {
                assert!(!s.remove(&format!("absent{n}")).await);
            }
            assert!(s.lock().left_while_loading.is_empty());
            assert!(s.read("unrelated").await.is_none());
            wait_loaded(&s).await;
            assert_eq!(s.total(), 0);
            assert!(s.lock().left_while_loading.is_empty());
        });
    }

    #[test]
    fn hit_before_scan_must_count_for_lru() {
        let root = tempfile::tempdir().unwrap();
        let s = new_store(root.path());
        let rt = runtime();
        for (k, age) in [("a", 120), ("b", 60)] {
            let p = s.path(k);
            std::fs::create_dir_all(p.parent().unwrap()).unwrap();
            let mut c = sample(k);
            c.entry.ttl = 3600.0;
            c.entry.timestamp = now() - age as f64;
            std::fs::write(&p, encode(&c)).unwrap();
            let f = std::fs::File::open(p).unwrap();
            f.set_modified(std::time::SystemTime::now() - Duration::from_secs(age))
                .unwrap();
        }
        {
            // Complete the first read before running the background scan.
            let _enter = rt.enter();
            assert!(futures::executor::block_on(s.read("a")).is_some());
            assert!(!s.lock().loaded);
        }
        rt.block_on(async {
            wait_loaded(&s).await;
            s.write(&sample("c")).await.unwrap();
        });
        let kept: Vec<_> = ["a", "b", "c"]
            .into_iter()
            .filter(|k| s.path(k).exists())
            .collect();
        eprintln!("after a hit on a, then write c: retained={kept:?}");
        assert_eq!(kept, vec!["a", "c"]);
    }
}

#[cfg(test)]
mod gw64_review_capacity {
    use super::*;

    fn hit_and_write_before_scan(limit_bytes: bool) {
        let root = tempfile::tempdir().unwrap();
        let time = now().floor() - 10.0;
        let answer = |key: &str| Cached {
            key: key.into(),
            entry: Entry {
                status: 200,
                headers: vec![],
                body: Bytes::from_static(b"x"),
                timestamp: time,
                ttl: 3600.0,
            },
            vary: vec![],
            variant: String::new(),
        };
        let a = encode(&answer("a"));
        let one = a.len() as u64;
        let (size, keys) = if limit_bytes { (one, 4) } else { (4 * one, 1) };
        let s = Store::new(root.path().to_owned(), vec![1], size, keys * KEY_BYTES);
        let p = s.path("a");
        std::fs::create_dir_all(p.parent().unwrap()).unwrap();
        std::fs::write(&p, a).unwrap();
        let rt = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        {
            // As in hit_before_scan_must_count_for_lru, run the I/O first.
            let _enter = rt.enter();
            assert!(futures::executor::block_on(s.read("a")).is_some());
            std::thread::sleep(Duration::from_millis(4));
            futures::executor::block_on(s.write(&answer("b"))).unwrap();
            assert!(!s.lock().loaded);
        }
        rt.block_on(async {
            tokio::time::timeout(Duration::from_secs(5), async {
                while !s.lock().loaded {
                    tokio::task::yield_now().await;
                }
            })
            .await
            .unwrap();
        });
        let files = scan(root.path());
        let disk: u64 = files.iter().map(|v| v.1).sum();
        let entries = s.lock().files.len();
        let tracked = s.total();
        let kept = (s.path("a").exists(), s.path("b").exists());
        eprintln!("{} max_bytes={size}, max_keys={keys}: entries={entries} tracked={tracked} files={} disk={disk} kept(A,B)={kept:?}", module_path!(), files.len());
        assert_eq!(
            (entries, tracked, files.len(), disk, kept),
            (1, one, 1, one, (false, true))
        );
    }

    #[test]
    fn key_limit_after_first_load() {
        hit_and_write_before_scan(false);
    }

    #[test]
    fn byte_limit_after_first_load() {
        hit_and_write_before_scan(true);
    }
}

#[cfg(test)]
mod gw64_review_order {
    use super::*;

    #[test]
    fn same_tick_hits_before_scan_use_hit_order() {
        let mut i = Index {
            loading: true,
            ..Index::default()
        };
        i.touch(Path::new("/a"), 50.0);
        i.touch(Path::new("/b"), 50.0);
        i.found([("/b".into(), 1, 10.0), ("/a".into(), 1, 20.0)].into_iter());
        let gone = i.evictions(100, 1, 51.0);
        assert_eq!(gone.as_slice(), &[Arc::<Path>::from(Path::new("/a"))]);
    }

    #[test]
    fn late_hits_cannot_revive_a_purge_or_an_eviction_during_scan() {
        let mut i = Index {
            loading: true,
            ..Index::default()
        };
        i.put("/evicted".into(), 100, 1.0);
        i.touch(Path::new("/purged"), 2.0);
        i.purged(Path::new("/purged"));
        assert_eq!(i.evictions(1, 1, 3.0).len(), 1);
        for p in ["/evicted", "/purged"] {
            i.touch(Path::new(p), 4.0);
            i.found(std::iter::once((p.into(), 100, 0.0)));
        }
        assert_eq!((i.files.len(), i.total, i.by_age.len()), (0, 0, 0));
    }

    #[test]
    fn rewrite_overrides_the_hit_and_old_snapshot_during_load() {
        let mut i = Index {
            loading: true,
            ..Index::default()
        };
        i.touch(Path::new("/a"), 1.0);
        i.purged(Path::new("/a"));
        i.put("/b".into(), 3, 2.0);
        i.put("/a".into(), 50, 3.0);
        i.found(std::iter::once(("/a".into(), 20, 0.0)));
        assert_eq!(i.total, 53);
        assert_eq!(
            i.evictions(1000, 1, 4.0),
            vec![Arc::<Path>::from(Path::new("/b"))]
        );
        assert_eq!(i.total, 50);
    }
}

#[cfg(test)]
mod gw64_batch_review {
    use super::*;
    use std::time::SystemTime;

    fn key(n: usize) -> String {
        format!("k{n:04}")
    }

    fn value(n: usize, body: &'static [u8]) -> Cached {
        Cached {
            key: key(n),
            entry: Entry {
                status: 200,
                headers: vec![],
                body: Bytes::from_static(body),
                timestamp: now().floor() - 10.0,
                ttl: 3600.0,
            },
            vary: vec![],
            variant: String::new(),
        }
    }

    fn seed(s: &Store, n: usize) {
        let time = SystemTime::now() - Duration::from_secs((n + 10) as u64);
        for a in 0..n {
            let path = s.path(&key(a));
            std::fs::create_dir_all(path.parent().unwrap()).unwrap();
            std::fs::write(&path, encode(&value(a, b"x"))).unwrap();
            std::fs::File::open(path)
                .unwrap()
                .set_modified(time + Duration::from_secs(a as u64))
                .unwrap();
        }
    }

    async fn wait_loaded(s: &Store) {
        tokio::time::timeout(Duration::from_secs(15), async {
            while !s.lock().loaded {
                tokio::task::yield_now().await;
            }
        })
        .await
        .expect("initial scan timed out");
    }

    fn verify(s: &Store, count: usize) {
        let files = scan(&s.root);
        let disk: u64 = files.iter().map(|v| v.1).sum();
        let i = s.lock();
        eprintln!(
            "loaded={} keys={} tracked={} files={} disk={} pending_hits={} pending_removals={}",
            i.loaded,
            i.files.len(),
            i.total,
            files.len(),
            disk,
            i.hit_while_loading.len(),
            i.left_while_loading.len()
        );
        assert!(i.loaded);
        assert!(i.left_while_loading.is_empty() && i.hit_while_loading.is_empty());
        assert_eq!(
            (files.len(), i.by_age.len(), i.files.len(), i.total),
            (count, count, count, disk)
        );
        assert!(i.files.len() <= s.max_keys && i.total <= s.max_size);
        for (p, size, _) in files {
            let m = &i.files[p.as_path()];
            assert_eq!(m.size, size);
            assert_eq!(i.by_age[&m.age].as_ref(), p.as_path());
        }
    }

    #[test]
    fn bytes_reconciled_over_three_batches_with_a_hot_old_file() {
        let root = tempfile::tempdir().unwrap();
        let n = 2 * SWEEP_BATCH + 5;
        let size = encode(&value(0, b"x")).len() as u64;
        let s = Store::new(
            root.path().to_owned(),
            vec![1],
            3 * size,
            (n as u64) * KEY_BYTES,
        );
        seed(&s, n);
        let rt = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        {
            let _entered = rt.enter();
            assert!(futures::executor::block_on(s.read(&key(0))).is_some());
            assert_eq!(s.lock().hit_while_loading.len(), 1);
        }
        rt.block_on(wait_loaded(&s));
        verify(&s, 3);
        for k in [0, n - 2, n - 1] {
            assert!(s.path(&key(k)).exists());
        }
    }

    #[tokio::test]
    async fn full_batch_with_a_delayed_delete_read_purge_and_real_rewrite() {
        let root = tempfile::tempdir().unwrap();
        let n = SWEEP_BATCH + 8;
        let s = Store::new(root.path().to_owned(), vec![1], u64::MAX, 8 * KEY_BYTES);
        seed(&s, n);
        let blocked = s.publish.of(&s.path(&key(0)));
        let other = |k: &usize| !std::ptr::eq(s.publish.of(&s.path(&key(*k))), blocked);
        let rewrite = (1..SWEEP_BATCH).find(other).unwrap();
        let purge = (SWEEP_BATCH..n).find(other).unwrap();
        let delay = blocked.lock().await;
        s.start();
        tokio::time::timeout(Duration::from_secs(15), async {
            while s.lock().left_while_loading.len() != SWEEP_BATCH {
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();
        assert!(!s.lock().loaded);
        assert_eq!(s.lock().files.len(), 8);
        assert!(s.read(&key(0)).await.is_some());
        assert!(s.read(&key(rewrite)).await.is_some());
        assert!(s.remove(&key(purge)).await);
        let replacement = value(rewrite, b"rewritten while its old delete waits");
        s.write(&replacement).await.unwrap();
        assert!(!s.lock().loaded);
        drop(delay);
        wait_loaded(&s).await;
        verify(&s, 8);
        assert!(!s.path(&key(0)).exists());
        assert!(!s.path(&key(purge)).exists());
        assert_eq!(s.read(&key(rewrite)).await, Some(replacement));
    }

    #[test]
    fn equal_times_keep_order_across_indexed_and_unindexed_hits() {
        let mut i = Index {
            loading: true,
            ..Index::default()
        };
        i.put("/indexed".into(), 1, 2.0);
        i.touch(Path::new("/a"), 10.0);
        i.touch(Path::new("/b"), 10.0);
        i.touch(Path::new("/indexed"), 10.0);
        i.touch(Path::new("/a"), 10.0);
        i.found(std::iter::once(("/a".into(), 1, 10.0)));
        i.found(std::iter::once(("/b".into(), 1, 8.0)));
        let got = i.evictions(100, 0, 12.0);
        assert_eq!(
            got,
            ["/b", "/indexed", "/a"].map(|p| Arc::<Path>::from(Path::new(p)))
        );
    }

    #[test]
    fn newer_file_time_wins_over_an_old_hit() {
        let mut i = Index {
            loading: true,
            ..Index::default()
        };
        i.touch(Path::new("/a"), 10.0);
        i.put("/b".into(), 1, 11.0);
        i.found(std::iter::once(("/a".into(), 1, 12.0)));
        assert_eq!(
            i.evictions(100, 1, 13.0),
            vec![Arc::<Path>::from(Path::new("/b"))]
        );
    }
}
