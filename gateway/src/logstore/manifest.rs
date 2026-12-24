// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! What a compactor did in an hour, and so which files of it a reader reads.
//!
//! The compactor writes its outputs (`c-*.parquet`) first, then this
//! manifest, naming the outputs and the files they replace, then (later)
//! deletes the replaced files. A reader reads:
//! - a compactor's output only when the manifest names it (one left by a
//!   compactor that died before its manifest is ignored, then deleted);
//! - a data plane's file unless the manifest replaced that very version of
//!   it. A data plane that crashed after an upload sends the same name
//!   again, with the same records and maybe more: that new version is read,
//!   and records seen twice are dropped by id.
//!
//! A compactor publishes only over the manifest it read when it started
//! (a conditional write on its version): one that ran past its lease and
//! wakes after a successor published cannot put back an older state. A
//! store without conditional updates (a local directory) compares the
//! version just before writing, which leaves a window: there, run one
//! compactor.

use object_store::path::Path;
use object_store::{
    ObjectMeta, ObjectStore, ObjectStoreExt, PutMode, PutOptions, PutPayload, UpdateVersion,
};
use serde::{Deserialize, Serialize};

use crate::logstore::layout::{self, COMPACTED, MANIFEST};

#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct Manifest {
    pub version: u32,
    /// Compactor outputs to read.
    pub outputs: Vec<String>,
    /// Files whose records are in the outputs.
    pub replaced: Vec<Replaced>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct Replaced {
    pub name: String,
    /// The version replaced (see [`version`]).
    pub version: String,
    /// When, in Unix nanoseconds: it is deleted a while after.
    pub at_ns: i64,
}

/// A file's version: its ETag, or its size and time.
pub fn version(meta: &ObjectMeta) -> String {
    meta.e_tag.clone().unwrap_or_else(|| {
        format!(
            "{}-{}",
            meta.size,
            meta.last_modified.timestamp_nanos_opt().unwrap_or_default()
        )
    })
}

impl Manifest {
    /// The files to read among those listed in an hour.
    pub fn live<'a>(&self, files: &'a [ObjectMeta]) -> Vec<&'a ObjectMeta> {
        files
            .iter()
            .filter(|f| layout::is_data(&f.location))
            .filter(|f| {
                let name = layout::name(&f.location);
                if name.starts_with(COMPACTED) {
                    self.outputs.iter().any(|o| o == name)
                } else {
                    let v = version(f);
                    !self
                        .replaced
                        .iter()
                        .any(|r| r.name == name && r.version == v)
                }
            })
            .collect()
    }
}

/// Times an hour is listed again while a compactor publishes in it.
const SETTLE_TRIES: usize = 3;

/// The manifest of an hour (empty when there is none), with what was listed
/// in it: a listing that holds every output the manifest names. The
/// manifest is read after the listing, so a compactor may publish in
/// between; its new outputs were not listed and the files they replaced
/// would be left out, so the hour is listed again.
pub async fn hour(
    store: &dyn ObjectStore,
    dir: &Path,
) -> Result<(Manifest, Vec<ObjectMeta>), String> {
    hour_for_update(store, dir)
        .await
        .map(|(m, files, _)| (m, files))
}

/// The version of the manifest a compactor read: none when there was none.
pub type Base = Option<UpdateVersion>;

/// As [`hour`], with the manifest's version, to publish over it with [`save`].
pub async fn hour_for_update(
    store: &dyn ObjectStore,
    dir: &Path,
) -> Result<(Manifest, Vec<ObjectMeta>, Base), String> {
    use futures::TryStreamExt;
    let mut missing = String::new();
    for _ in 0..SETTLE_TRIES {
        let mut files: Vec<ObjectMeta> = store
            .list(Some(dir))
            .try_collect()
            .await
            .map_err(|e| format!("list {dir}: {e}"))?;
        // by name, as S3 lists them, on every store: no result hangs on
        // the order (a record is its place), but reads stay the same
        files.sort_by(|a, b| a.location.cmp(&b.location));
        let (manifest, base) = if files.iter().any(|f| layout::name(&f.location) == MANIFEST) {
            load(store, &dir.clone().join(MANIFEST)).await?
        } else {
            (Manifest::default(), None)
        };
        match manifest.outputs.iter().find(|o| {
            !files
                .iter()
                .any(|f| layout::name(&f.location) == o.as_str())
        }) {
            None => return Ok((manifest, files, base)),
            Some(o) => missing = o.clone(),
        }
    }
    Err(format!(
        "{dir}: the manifest names {missing}, which is not there: the hour is being compacted, \
         try again"
    ))
}

async fn load(store: &dyn ObjectStore, path: &Path) -> Result<(Manifest, Base), String> {
    match store.get(path).await {
        Ok(got) => {
            let base = UpdateVersion {
                e_tag: got.meta.e_tag.clone(),
                version: got.meta.version.clone(),
            };
            let bytes = got.bytes().await.map_err(|e| format!("read {path}: {e}"))?;
            let m = serde_json::from_slice(&bytes).map_err(|e| format!("{path}: {e}"))?;
            Ok((m, Some(base)))
        }
        Err(object_store::Error::NotFound { .. }) => Ok((Manifest::default(), None)),
        Err(e) => Err(format!("read {path}: {e}")),
    }
}

/// What came of publishing a manifest.
#[derive(Debug, Clone, PartialEq)]
pub enum Saved {
    /// Written: its version, to publish over it again.
    Published(Base),
    /// Someone published since `base` was read: nothing was written.
    Superseded,
}

/// Publishes `m` over the manifest read at `base`, unless it changed since.
pub async fn save(
    store: &dyn ObjectStore,
    dir: &Path,
    m: &Manifest,
    base: &Base,
) -> Result<Saved, String> {
    let path = dir.clone().join(MANIFEST);
    let body = serde_json::to_vec_pretty(m).map_err(|e| e.to_string())?;
    let fail = |e: object_store::Error| format!("write {path}: {e}");
    let mode = match base {
        None => PutMode::Create,
        Some(v) => PutMode::Update(v.clone()),
    };
    let put = |mode: PutMode| {
        let opts = PutOptions {
            mode,
            ..Default::default()
        };
        store.put_opts(&path, PutPayload::from(body.clone()), opts)
    };
    let published = |r: object_store::PutResult| {
        Saved::Published(Some(UpdateVersion {
            e_tag: r.e_tag,
            version: r.version,
        }))
    };
    match put(mode).await {
        Ok(r) => Ok(published(r)),
        Err(object_store::Error::AlreadyExists { .. })
        | Err(object_store::Error::Precondition { .. }) => Ok(Saved::Superseded),
        Err(object_store::Error::NotImplemented { .. }) => {
            // No conditional update here: compare, then write.
            let now = match store.head(&path).await {
                Ok(meta) => Some((meta.e_tag, meta.version)),
                Err(object_store::Error::NotFound { .. }) => None,
                Err(e) => return Err(fail(e)),
            };
            let read = base.as_ref().map(|v| (v.e_tag.clone(), v.version.clone()));
            if now != read {
                return Ok(Saved::Superseded);
            }
            put(PutMode::Overwrite).await.map(published).map_err(fail)
        }
        Err(e) => Err(fail(e)),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn meta(name: &str, etag: &str) -> ObjectMeta {
        ObjectMeta {
            location: Path::from(format!("logs/p/2026/12/22/10/{name}")),
            last_modified: Default::default(),
            size: 10,
            e_tag: Some(etag.into()),
            version: None,
        }
    }

    #[test]
    fn readers_skip_what_was_replaced_and_unnamed_outputs() {
        let files = [
            meta("a-1-1.parquet", "e1"),
            meta("b-1-1.parquet", "e2"),
            meta("c-1.parquet", "e3"),
            meta("c-2.parquet", "e4"),
            meta("_compacted.json", "e5"),
            meta("_lease.json", "e6"),
        ];
        let names = |m: &Manifest| -> Vec<&str> {
            m.live(&files)
                .iter()
                .map(|f| layout::name(&f.location))
                .collect()
        };
        assert_eq!(
            names(&Manifest::default()),
            ["a-1-1.parquet", "b-1-1.parquet"],
            "an output without a manifest is a leftover"
        );
        let m = Manifest {
            version: 1,
            outputs: vec!["c-1.parquet".into()],
            replaced: vec![
                Replaced {
                    name: "a-1-1.parquet".into(),
                    version: "e1".into(),
                    at_ns: 0,
                },
                Replaced {
                    name: "b-1-1.parquet".into(),
                    version: "old".into(),
                    at_ns: 0,
                },
            ],
        };
        // b was uploaded again after its first version was compacted.
        assert_eq!(names(&m), ["b-1-1.parquet", "c-1.parquet"]);
    }

    #[tokio::test]
    async fn manifests_round_trip() {
        let tmp = tempfile::tempdir().unwrap();
        let b = crate::logstore::bucket::open(tmp.path().to_str().unwrap()).unwrap();
        let dir = Path::from("logs/p/2026/12/22/10");
        let (m, files) = hour(b.store.as_ref(), &dir).await.unwrap();
        assert_eq!((m, files.len()), (Manifest::default(), 0));
        let m = Manifest {
            version: 1,
            outputs: vec!["c-1.parquet".into()],
            replaced: vec![],
        };
        b.store
            .put(
                &dir.clone().join("c-1.parquet"),
                PutPayload::from_static(b"x"),
            )
            .await
            .unwrap();
        save(b.store.as_ref(), &dir, &m, &None).await.unwrap();
        let (got, files) = hour(b.store.as_ref(), &dir).await.unwrap();
        assert_eq!(got, m);
        assert_eq!(files.len(), 2);
    }

    // A manifest naming an output the listing did not see was written after
    // the listing: reading the hour with it would leave out what that output
    // merged. The hour is read again; if it never settles, that is an error,
    // not an hour with records missing.
    #[tokio::test]
    async fn a_manifest_newer_than_its_listing_is_not_read_alone() {
        let tmp = tempfile::tempdir().unwrap();
        let b = crate::logstore::bucket::open(tmp.path().to_str().unwrap()).unwrap();
        let dir = Path::from("logs/p/2026/12/22/10");
        let m = Manifest {
            version: 1,
            outputs: vec!["c-new.parquet".into()],
            replaced: vec![],
        };
        save(b.store.as_ref(), &dir, &m, &None).await.unwrap();
        let err = hour(b.store.as_ref(), &dir).await.unwrap_err();
        assert!(err.contains("c-new.parquet"), "{err}");
    }

    fn named(output: &str) -> Manifest {
        Manifest {
            version: 1,
            outputs: vec![output.into()],
            replaced: vec![],
        }
    }

    // A read the hour, then stalled (past its lease); B took the hour over
    // and published. A wakes and publishes what it prepared: B's manifest
    // must stay, whatever kind of store.
    async fn a_late_publisher_does_not_replace_its_successor(store: &dyn ObjectStore) {
        let dir = Path::from("logs/p/2026/12/22/10");
        for name in ["c-a.parquet", "c-b.parquet"] {
            store
                .put(&dir.clone().join(name), PutPayload::from_static(b"x"))
                .await
                .unwrap();
        }
        let (_, _, a_base) = hour_for_update(store, &dir).await.unwrap();
        let (_, _, b_base) = hour_for_update(store, &dir).await.unwrap();
        let b = named("c-b.parquet");
        let saved = save(store, &dir, &b, &b_base).await.unwrap();
        assert!(matches!(saved, Saved::Published(_)), "{saved:?}");
        let late = save(store, &dir, &named("c-a.parquet"), &a_base)
            .await
            .unwrap();
        assert_eq!(late, Saved::Superseded);
        assert_eq!(hour(store, &dir).await.unwrap().0, b);

        // And again once a manifest exists: B publishes over its own.
        let Saved::Published(b_next) = saved else {
            unreachable!()
        };
        let (_, _, a_base) = hour_for_update(store, &dir).await.unwrap();
        let b2 = Manifest {
            version: 1,
            outputs: vec!["c-b.parquet".into(), "c-a.parquet".into()],
            replaced: vec![],
        };
        assert!(matches!(
            save(store, &dir, &b2, &b_next).await.unwrap(),
            Saved::Published(_)
        ));
        let late = save(store, &dir, &named("c-a.parquet"), &a_base)
            .await
            .unwrap();
        assert_eq!(late, Saved::Superseded);
        assert_eq!(hour(store, &dir).await.unwrap().0, b2);
    }

    #[tokio::test]
    async fn a_late_publisher_does_not_replace_its_successor_in_a_bucket() {
        a_late_publisher_does_not_replace_its_successor(&object_store::memory::InMemory::new())
            .await;
    }

    #[tokio::test]
    async fn a_late_publisher_does_not_replace_its_successor_in_a_directory() {
        let tmp = tempfile::tempdir().unwrap();
        let b = crate::logstore::bucket::open(tmp.path().to_str().unwrap()).unwrap();
        a_late_publisher_does_not_replace_its_successor(b.store.as_ref()).await;
    }
}
