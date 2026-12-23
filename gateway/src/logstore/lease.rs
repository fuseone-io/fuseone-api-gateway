// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! A lease kept in the bucket itself, so that compactors on many machines
//! share the hours without a database: an object written only if absent
//! (`PutMode::Create`), holding its owner and when it expires. An expired
//! lease is taken over by a conditional update on its ETag, so two takers
//! cannot both win (a store without conditional updates, as a local
//! directory, deletes and creates it again).

use object_store::path::Path;
use object_store::{ObjectStore, ObjectStoreExt, PutMode, PutOptions, PutPayload, UpdateVersion};
use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
struct Body {
    owner: String,
    expires_ns: i64,
}

#[derive(Debug, Clone, PartialEq)]
pub struct Lease {
    pub path: Path,
    pub owner: String,
    /// When it runs out, in Unix nanoseconds.
    pub expires_ns: i64,
    /// The version written, to give it back only if it is still this one.
    version: UpdateVersion,
}

impl Lease {
    /// Whether it still holds at `now_ns`.
    pub fn held_at(&self, now_ns: i64) -> bool {
        now_ns < self.expires_ns
    }
}

/// Takes the lease at `path` for `ttl_ns`, unless someone else holds it.
pub async fn acquire(
    store: &dyn ObjectStore,
    path: &Path,
    owner: &str,
    ttl_ns: i64,
    now_ns: i64,
) -> Result<Option<Lease>, String> {
    let body = || -> PutPayload {
        serde_json::to_vec(&Body {
            owner: owner.into(),
            expires_ns: now_ns + ttl_ns,
        })
        .unwrap_or_default()
        .into()
    };
    let put = |mode: PutMode| {
        let opts = PutOptions {
            mode,
            ..Default::default()
        };
        store.put_opts(path, body(), opts)
    };
    let held = |r: object_store::PutResult| Lease {
        path: path.clone(),
        owner: owner.into(),
        expires_ns: now_ns + ttl_ns,
        version: UpdateVersion {
            e_tag: r.e_tag,
            version: r.version,
        },
    };
    match put(PutMode::Create).await {
        Ok(r) => return Ok(Some(held(r))),
        Err(object_store::Error::AlreadyExists { .. }) => {}
        Err(e) => return Err(format!("lease {path}: {e}")),
    }
    let current = match store.get(path).await {
        Ok(g) => g,
        // Released meanwhile: try again next time.
        Err(object_store::Error::NotFound { .. }) => return Ok(None),
        Err(e) => return Err(format!("lease {path}: {e}")),
    };
    let version = UpdateVersion {
        e_tag: current.meta.e_tag.clone(),
        version: current.meta.version.clone(),
    };
    let bytes = current
        .bytes()
        .await
        .map_err(|e| format!("lease {path}: {e}"))?;
    if let Ok(b) = serde_json::from_slice::<Body>(&bytes) {
        if b.expires_ns > now_ns && b.owner != owner {
            return Ok(None);
        }
    }
    match put(PutMode::Update(version)).await {
        Ok(r) => Ok(Some(held(r))),
        Err(object_store::Error::Precondition { .. })
        | Err(object_store::Error::AlreadyExists { .. }) => Ok(None),
        Err(object_store::Error::NotImplemented { .. }) => {
            let _ = store.delete(path).await;
            match put(PutMode::Create).await {
                Ok(r) => Ok(Some(held(r))),
                Err(object_store::Error::AlreadyExists { .. }) => Ok(None),
                Err(e) => Err(format!("lease {path}: {e}")),
            }
        }
        Err(e) => Err(format!("lease {path}: {e}")),
    }
}

/// Gives the lease back, if it is still the one taken: a holder that ran
/// out of time must not take its successor's.
pub async fn release(store: &dyn ObjectStore, lease: &Lease) {
    // Where the store has conditional updates: mark it run out, only if
    // nobody wrote it since.
    let gone = serde_json::to_vec(&Body {
        owner: lease.owner.clone(),
        expires_ns: 0,
    })
    .unwrap_or_default();
    let opts = PutOptions {
        mode: PutMode::Update(lease.version.clone()),
        ..Default::default()
    };
    match store.put_opts(&lease.path, gone.into(), opts).await {
        Err(object_store::Error::NotImplemented { .. }) => {}
        _ => return,
    }
    // Elsewhere (a local directory): delete it if it is still ours.
    let Ok(current) = store.get(&lease.path).await else {
        return;
    };
    let Ok(bytes) = current.bytes().await else {
        return;
    };
    if serde_json::from_slice::<Body>(&bytes)
        .is_ok_and(|b| b.owner == lease.owner && b.expires_ns == lease.expires_ns)
    {
        let _ = store.delete(&lease.path).await;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn one_holder_until_it_expires() {
        let tmp = tempfile::tempdir().unwrap();
        let b = crate::logstore::bucket::open(tmp.path().to_str().unwrap()).unwrap();
        let s = b.store.as_ref();
        let p = Path::from("logs/p/2026/12/22/10/_lease.json");
        let a = acquire(s, &p, "a", 100, 1000).await.unwrap();
        assert!(a.is_some());
        assert_eq!(acquire(s, &p, "b", 100, 1050).await.unwrap(), None);
        // Its owner may renew it.
        assert!(acquire(s, &p, "a", 100, 1050).await.unwrap().is_some());
        // Expired: taken over.
        let b2 = acquire(s, &p, "b", 100, 1200).await.unwrap();
        assert_eq!(b2.as_ref().map(|l| l.owner.as_str()), Some("b"));
        assert_eq!(acquire(s, &p, "a", 100, 1250).await.unwrap(), None);
        release(s, &b2.unwrap()).await;
        assert!(acquire(s, &p, "a", 100, 1260).await.unwrap().is_some());
    }

    // A holder whose lease ran out, and was taken over, gives back nothing:
    // the new holder keeps it.
    #[tokio::test]
    async fn a_lease_taken_over_is_not_given_back_by_its_old_holder() {
        let tmp = tempfile::tempdir().unwrap();
        let b = crate::logstore::bucket::open(tmp.path().to_str().unwrap()).unwrap();
        let s = b.store.as_ref();
        let p = Path::from("logs/p/2026/12/22/10/_lease.json");
        let old = acquire(s, &p, "a", 100, 1000).await.unwrap().unwrap();
        assert!(old.held_at(1050) && !old.held_at(1100));
        let new = acquire(s, &p, "b", 100, 1200).await.unwrap().unwrap();
        release(s, &old).await;
        assert_eq!(acquire(s, &p, "c", 100, 1250).await.unwrap(), None);
        release(s, &new).await;
        assert!(acquire(s, &p, "c", 100, 1260).await.unwrap().is_some());
    }
}
