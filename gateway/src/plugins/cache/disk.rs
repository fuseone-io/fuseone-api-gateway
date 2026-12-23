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
use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::Duration;

const MAGIC: &[u8] = b"FUSEONE-GW-CACHE 1\n";
/// nginx's `inactive` in APISIX's template.
const INACTIVE_SECS: f64 = 86400.0;
/// Bytes of keys zone per key, about nginx's.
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
    last_access: f64,
}

#[derive(Default)]
struct Index {
    files: HashMap<PathBuf, Meta>,
    total: u64,
    loaded: bool,
}

impl Index {
    fn put(&mut self, path: PathBuf, size: u64, last_access: f64) {
        if let Some(old) = self.files.insert(path, Meta { size, last_access }) {
            self.total -= old.size;
        }
        self.total += size;
    }

    fn drop_file(&mut self, path: &Path) -> bool {
        match self.files.remove(path) {
            Some(m) => {
                self.total -= m.size;
                true
            }
            None => false,
        }
    }

    /// Files to delete: unused for a day, then the least recently used
    /// while over the limits.
    fn evictions(&mut self, max_size: u64, max_keys: usize, at: f64) -> Vec<PathBuf> {
        let mut out: Vec<PathBuf> = self
            .files
            .iter()
            .filter(|(_, m)| at - m.last_access > INACTIVE_SECS)
            .map(|(p, _)| p.clone())
            .collect();
        for p in &out {
            self.drop_file(p);
        }
        if self.total > max_size || self.files.len() > max_keys {
            let mut by_age: Vec<(f64, PathBuf)> = self
                .files
                .iter()
                .map(|(p, m)| (m.last_access, p.clone()))
                .collect();
            by_age.sort_by(|a, b| a.0.total_cmp(&b.0));
            for (_, p) in by_age {
                if self.total <= max_size && self.files.len() <= max_keys {
                    break;
                }
                self.drop_file(&p);
                out.push(p);
            }
        }
        out
    }
}

pub struct Store {
    root: PathBuf,
    levels: Vec<usize>,
    max_size: u64,
    max_keys: usize,
    index: Arc<Mutex<Index>>,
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
        self.index.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// Indexes the files already on disk and starts the hourly sweep of
    /// unused ones, once (needs a Tokio runtime).
    fn start(&self) {
        self.manager.get_or_init(|| {
            let Ok(rt) = tokio::runtime::Handle::try_current() else {
                return;
            };
            let root = self.root.clone();
            let index = self.index.clone();
            rt.spawn(async move {
                let found = tokio::task::spawn_blocking(move || scan(&root))
                    .await
                    .unwrap_or_default();
                let mut i = index.lock().unwrap_or_else(|e| e.into_inner());
                for (p, size, at) in found {
                    if !i.files.contains_key(&p) {
                        i.put(p, size, at);
                    }
                }
                i.loaded = true;
            });
            let index = Arc::downgrade(&self.index);
            let (max_size, max_keys) = (self.max_size, self.max_keys);
            rt.spawn(async move {
                let mut tick = tokio::time::interval(std::time::Duration::from_secs(3600));
                tick.tick().await;
                loop {
                    tick.tick().await;
                    let Some(index) = index.upgrade() else { return };
                    let gone = index.lock().unwrap_or_else(|e| e.into_inner()).evictions(
                        max_size,
                        max_keys,
                        now(),
                    );
                    for p in gone {
                        let _ = tokio::fs::remove_file(p).await;
                    }
                }
            });
        });
    }

    /// The answer stored under `key`, expired or not.
    pub async fn read(&self, key: &str) -> Option<Cached> {
        self.start();
        let path = self.path(key);
        let raw = tokio::fs::read(&path).await.ok()?;
        let cached = decode(&raw).filter(|c| c.key == key);
        if cached.is_some() {
            let size = raw.len() as u64;
            self.lock().put(path, size, now());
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
        if let Err(e) = tokio::fs::rename(&tmp, &path).await {
            let _ = tokio::fs::remove_file(&tmp).await;
            return Err(e);
        }
        let gone = {
            let mut i = self.lock();
            i.put(path.clone(), raw.len() as u64, now());
            i.evictions(self.max_size, self.max_keys, now())
        };
        for p in gone {
            let _ = tokio::fs::remove_file(p).await;
        }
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
        self.lock().drop_file(&path);
        tokio::fs::remove_file(&path).await.is_ok()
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
            vec![PathBuf::from("/a")]
        );
        assert_eq!(i.total, 10);
        // too many keys: the least recently used goes
        i.put("/c".into(), 10, INACTIVE_SECS + 1.0);
        assert_eq!(
            i.evictions(1 << 20, 1, INACTIVE_SECS + 1.0),
            vec![PathBuf::from("/b")]
        );
    }

    #[test]
    fn a_damaged_file_is_a_miss() {
        assert!(decode(b"garbage").is_none());
        let mut raw = encode(&cached("k", "body"));
        assert!(decode(&raw).is_some());
        raw.truncate(MAGIC.len() + 4);
        assert!(decode(&raw).is_none());
    }
}
