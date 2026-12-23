// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! State that outlives a configuration revision: counters of limit-count,
//! limit-req and limit-conn. Plugins are rebuilt on every revision; looking
//! their state up here by (owner, plugin, configuration) keeps counters when
//! something else in the configuration changes. A changed plugin
//! configuration starts afresh, as in APISIX.
//!
//! Entries are weak: state lives as long as some revision uses it.

use std::any::{Any, TypeId};
use std::collections::HashMap;
use std::sync::{Arc, Mutex, Weak};

type Key = (TypeId, String);
type Entries = HashMap<Key, Weak<dyn Any + Send + Sync>>;

#[cfg(not(test))]
fn with_entries<R>(f: impl FnOnce(&mut Entries) -> R) -> R {
    use std::sync::OnceLock;
    static ENTRIES: OnceLock<Mutex<Entries>> = OnceLock::new();
    let mut guard = ENTRIES
        .get_or_init(Default::default)
        .lock()
        .unwrap_or_else(|p| p.into_inner());
    f(&mut guard)
}

// One registry per test thread, so tests that build the same routes do not
// share counters.
#[cfg(test)]
fn with_entries<R>(f: impl FnOnce(&mut Entries) -> R) -> R {
    thread_local! {
        static ENTRIES: Mutex<Entries> = Mutex::default();
    }
    ENTRIES.with(|m| f(&mut m.lock().unwrap()))
}

/// The state stored under `key`, created by `init` when absent.
pub fn shared<T: Any + Send + Sync>(key: &str, init: impl FnOnce() -> T) -> Arc<T> {
    with_entries(|entries| {
        let k = (TypeId::of::<T>(), key.to_string());
        if let Some(found) = entries.get(&k).and_then(Weak::upgrade) {
            if let Ok(state) = found.downcast::<T>() {
                return state;
            }
        }
        let state = Arc::new(init());
        let erased: Arc<dyn Any + Send + Sync> = state.clone();
        entries.insert(k, Arc::downgrade(&erased));
        state
    })
}

/// Forgets entries no revision uses anymore.
pub fn prune() {
    with_entries(|entries| entries.retain(|_, w| w.strong_count() > 0));
}

/// Number of entries, live or not (for tests).
#[cfg(test)]
fn len() -> usize {
    with_entries(|e| e.len())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicU64, Ordering};

    #[test]
    fn same_key_shares_state_while_alive() {
        let a = shared("route:1|limit|{}", || AtomicU64::new(0));
        a.fetch_add(5, Ordering::Relaxed);
        let b = shared("route:1|limit|{}", || AtomicU64::new(0));
        assert_eq!(b.load(Ordering::Relaxed), 5);
        assert!(Arc::ptr_eq(&a, &b));

        let other = shared("route:2|limit|{}", || AtomicU64::new(0));
        assert_eq!(other.load(Ordering::Relaxed), 0);
    }

    #[test]
    fn state_is_dropped_with_its_last_user() {
        let a = shared("k", || AtomicU64::new(1));
        a.fetch_add(1, Ordering::Relaxed);
        drop(a);
        let b = shared("k", || AtomicU64::new(1));
        assert_eq!(b.load(Ordering::Relaxed), 1);
    }

    #[test]
    fn types_do_not_collide() {
        let a = shared("k", || AtomicU64::new(7));
        let b = shared("k", || String::from("x"));
        assert_eq!(a.load(Ordering::Relaxed), 7);
        assert_eq!(*b, "x");
    }

    #[test]
    fn prune_forgets_dead_entries() {
        let keep = shared("keep", || 1u8);
        drop(shared("gone", || 2u8));
        assert_eq!(len(), 2);
        prune();
        assert_eq!(len(), 1);
        assert_eq!(*keep, 1);
    }
}
