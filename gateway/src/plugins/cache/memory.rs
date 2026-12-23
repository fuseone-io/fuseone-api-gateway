// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! In-memory cache zone, as nginx's `lua_shared_dict` that APISIX's memory
//! strategy uses: bounded by bytes, least recently used out first, and an
//! expired item still readable as stale until it is evicted or replaced.

use super::{now, Entry};
use std::collections::{BTreeMap, HashMap};
use std::sync::{Arc, Mutex};

/// The Vary index of a cache key: the headers its answers vary on, and the
/// signatures of the variants stored.
#[derive(Debug, Clone, PartialEq)]
pub struct VaryIndex {
    pub vary: Vec<String>,
    pub variants: Vec<String>,
}

#[derive(Debug, Clone, PartialEq)]
pub enum Item {
    Entry(Entry),
    Index(VaryIndex),
}

impl Item {
    fn size(&self) -> usize {
        match self {
            Item::Entry(e) => e.size(),
            Item::Index(i) => {
                i.vary
                    .iter()
                    .chain(&i.variants)
                    .map(|s| s.len() + 16)
                    .sum::<usize>()
                    + 64
            }
        }
    }
}

/// What a lookup finds.
#[derive(Debug, PartialEq)]
pub enum Get {
    Found(Arc<Item>),
    Expired(Arc<Item>),
    NotFound,
}

struct Slot {
    item: Arc<Item>,
    /// Unix time it expires at, if it does.
    expires: Option<f64>,
    tick: u64,
    size: usize,
}

#[derive(Default)]
struct Inner {
    map: HashMap<String, Slot>,
    /// Least recently used first.
    lru: BTreeMap<u64, String>,
    tick: u64,
    used: usize,
}

impl Inner {
    fn touch(&mut self, key: &str) {
        self.tick += 1;
        let tick = self.tick;
        if let Some(slot) = self.map.get_mut(key) {
            self.lru.remove(&slot.tick);
            slot.tick = tick;
            self.lru.insert(tick, key.to_string());
        }
    }

    fn remove(&mut self, key: &str) {
        if let Some(slot) = self.map.remove(key) {
            self.lru.remove(&slot.tick);
            self.used -= slot.size;
        }
    }
}

pub struct Store {
    capacity: usize,
    inner: Mutex<Inner>,
}

impl Store {
    pub fn new(capacity: u64) -> Self {
        Store {
            capacity: capacity as usize,
            inner: Mutex::new(Inner::default()),
        }
    }

    /// The item, or whether it expired (shdict's `get_stale`).
    pub fn get(&self, key: &str) -> Get {
        let mut inner = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        let Some(slot) = inner.map.get(key) else {
            return Get::NotFound;
        };
        let item = slot.item.clone();
        if slot.expires.is_some_and(|t| t <= now()) {
            return Get::Expired(item);
        }
        inner.touch(key);
        Get::Found(item)
    }

    /// The item, expired or not.
    pub fn get_stale(&self, key: &str) -> Option<Arc<Item>> {
        match self.get(key) {
            Get::Found(i) | Get::Expired(i) => Some(i),
            Get::NotFound => None,
        }
    }

    /// Stores the item for `ttl` seconds (0: no expiry), evicting the least
    /// recently used items to make room.
    pub fn set(&self, key: &str, item: Item, ttl: f64) -> Result<(), &'static str> {
        let size = item.size() + key.len();
        if size > self.capacity {
            return Err("no memory");
        }
        let mut inner = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        inner.remove(key);
        while inner.used + size > self.capacity {
            let Some((_, oldest)) = inner.lru.pop_first() else {
                break;
            };
            if let Some(slot) = inner.map.remove(&oldest) {
                inner.used -= slot.size;
            }
        }
        inner.tick += 1;
        let tick = inner.tick;
        inner.lru.insert(tick, key.to_string());
        inner.used += size;
        inner.map.insert(
            key.to_string(),
            Slot {
                item: Arc::new(item),
                expires: (ttl > 0.0).then(|| now() + ttl),
                tick,
                size,
            },
        );
        Ok(())
    }

    pub fn purge(&self, key: &str) {
        self.inner
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .remove(key);
    }

    #[cfg(test)]
    pub fn used(&self) -> usize {
        self.inner.lock().unwrap().used
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn entry(body: &str) -> Item {
        Item::Entry(Entry {
            status: 200,
            headers: vec![],
            body: bytes::Bytes::copy_from_slice(body.as_bytes()),
            ttl: 10.0,
            timestamp: now(),
        })
    }

    #[test]
    fn finds_what_it_keeps_and_forgets_what_is_purged() {
        let s = Store::new(1 << 20);
        assert_eq!(s.get("a"), Get::NotFound);
        s.set("a", entry("x"), 10.0).unwrap();
        assert!(matches!(s.get("a"), Get::Found(_)));
        s.purge("a");
        assert_eq!(s.get("a"), Get::NotFound);
        assert_eq!(s.used(), 0);
    }

    #[test]
    fn an_expired_item_reads_as_expired_until_replaced() {
        let s = Store::new(1 << 20);
        s.set("a", entry("x"), 0.001).unwrap();
        std::thread::sleep(std::time::Duration::from_millis(5));
        assert!(matches!(s.get("a"), Get::Expired(_)));
        assert!(s.get_stale("a").is_some());
        s.set("a", entry("y"), 0.0).unwrap();
        assert!(matches!(s.get("a"), Get::Found(_)), "ttl 0 never expires");
    }

    #[test]
    fn the_least_recently_used_goes_first_when_full() {
        let one = entry(&"x".repeat(400)).size() + 1;
        let s = Store::new((one * 3) as u64);
        for k in ["a", "b", "c"] {
            s.set(k, entry(&"x".repeat(400)), 10.0).unwrap();
        }
        // reading "a" makes "b" the oldest
        assert!(matches!(s.get("a"), Get::Found(_)));
        s.set("d", entry(&"x".repeat(400)), 10.0).unwrap();
        assert_eq!(s.get("b"), Get::NotFound);
        for k in ["a", "c", "d"] {
            assert!(matches!(s.get(k), Get::Found(_)), "{k}");
        }
        assert!(s.set("big", entry(&"x".repeat(one * 4)), 1.0).is_err());
    }
}
