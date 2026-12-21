//! Configuration sources. Each source produces a full snapshot; the watcher
//! compiles a new revision only when the snapshot changed and swaps it in
//! atomically, so requests in flight keep the revision they started with.
//!
//! Sources in this proof of concept:
//! - a JSON snapshot file;
//! - the APISIX Admin API, polled, to run side by side with APISIX on the
//!   same routes.
//!
//! The target design is a stream from the control plane (Postgres as the
//! source of truth); it plugs in here as another source.

use crate::config::{parse_admin_list, Snapshot};
use crate::engine::{compile, Compiled};
use crate::metrics::metrics;
use crate::tls;
use arc_swap::ArcSwap;
use log::{error, info, warn};
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

#[derive(Debug, Clone)]
pub enum Source {
    File(PathBuf),
    AdminApi { url: String, key: String },
}

impl Source {
    pub async fn fetch(&self, http: &reqwest::Client) -> Result<Snapshot, String> {
        match self {
            Source::File(path) => {
                let text = tokio::fs::read_to_string(path)
                    .await
                    .map_err(|e| format!("reading {}: {e}", path.display()))?;
                Snapshot::from_json(&text)
            }
            Source::AdminApi { url, key } => {
                let get = |resource: &'static str| {
                    let url = format!("{}/apisix/admin/{resource}", url.trim_end_matches('/'));
                    let req = http.get(url).header("X-API-KEY", key.as_str());
                    async move {
                        let resp = req.send().await.map_err(|e| format!("{resource}: {e}"))?;
                        if !resp.status().is_success() {
                            return Err(format!("{resource}: HTTP {}", resp.status()));
                        }
                        resp.json::<serde_json::Value>()
                            .await
                            .map_err(|e| format!("{resource}: {e}"))
                    }
                };
                let (
                    routes,
                    services,
                    upstreams,
                    consumers,
                    plugin_configs,
                    global_rules,
                    consumer_groups,
                    plugin_metadata,
                ) = tokio::try_join!(
                    get("routes"),
                    get("services"),
                    get("upstreams"),
                    get("consumers"),
                    get("plugin_configs"),
                    get("global_rules"),
                    get("consumer_groups"),
                    get("plugin_metadata")
                )?;
                Ok(Snapshot {
                    routes: parse_admin_list(&routes)?,
                    services: parse_admin_list(&services)?,
                    upstreams: parse_admin_list(&upstreams)?,
                    consumers: parse_admin_list(&consumers)?,
                    plugin_configs: parse_admin_list(&plugin_configs)?,
                    global_rules: parse_admin_list(&global_rules)?,
                    consumer_groups: parse_admin_list(&consumer_groups)?,
                    plugin_metadata: parse_admin_list(&plugin_metadata)?,
                    // The Admin API never returns private keys: certificates
                    // come from --tls-cert-dir.
                    ssls: Vec::new(),
                })
            }
        }
    }
}

pub type Store = Arc<ArcSwap<Compiled>>;

/// The configuration source plus the certificate directory, read together so
/// that certificate changes go through the same compile-and-swap.
struct Sources {
    source: Source,
    cert_dir: Option<PathBuf>,
    skip_plugins: Vec<String>,
}

impl Sources {
    async fn fetch(&self, http: &reqwest::Client) -> Result<Snapshot, String> {
        let mut snapshot = self.source.fetch(http).await?;
        if let Some(dir) = &self.cert_dir {
            let dir = dir.clone();
            let ssls = tokio::task::spawn_blocking(move || tls::load_dir(&dir))
                .await
                .map_err(|e| e.to_string())??;
            snapshot.ssls.extend(ssls);
        }
        snapshot.remove_plugins(&self.skip_plugins);
        Ok(snapshot)
    }
}

fn publish(store: &Store, snapshot: &Snapshot, revision: u64) {
    let compiled = compile(snapshot, revision);
    for w in &compiled.warnings {
        warn!("config revision {revision}: {w}");
    }
    info!(
        "serving config revision {revision} ({} routes)",
        compiled.routes.len()
    );
    store.store(Arc::new(compiled));
    metrics().config_revision.set(revision as i64);
}

/// Loads the first snapshot, then watches the source in a background thread.
/// Fails when the first load fails, so a misconfigured gateway does not
/// start serving 404 for everything.
pub fn start(
    source: Source,
    cert_dir: Option<PathBuf>,
    skip_plugins: Vec<String>,
    interval: Duration,
) -> Result<Store, String> {
    let source = Sources {
        source,
        cert_dir,
        skip_plugins,
    };
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .map_err(|e| e.to_string())?;
    let http = reqwest::Client::builder()
        .timeout(Duration::from_secs(10))
        .build()
        .map_err(|e| e.to_string())?;
    let first = rt.block_on(source.fetch(&http))?;
    let store: Store = Arc::new(ArcSwap::from_pointee(compile(&Snapshot::default(), 0)));
    publish(&store, &first, 1);
    metrics().config_reloads.with_label_values(&["ok"]).inc();

    let watched = store.clone();
    std::thread::Builder::new()
        .name("config-watcher".into())
        .spawn(move || {
            let mut last = first;
            let mut revision = 1;
            loop {
                std::thread::sleep(interval);
                match rt.block_on(source.fetch(&http)) {
                    Ok(snapshot) if snapshot != last => {
                        revision += 1;
                        publish(&watched, &snapshot, revision);
                        metrics().config_reloads.with_label_values(&["ok"]).inc();
                        last = snapshot;
                    }
                    Ok(_) => {}
                    Err(e) => {
                        // Keep serving the last good revision.
                        error!("config reload failed, keeping revision {revision}: {e}");
                        metrics().config_reloads.with_label_values(&["error"]).inc();
                    }
                }
            }
        })
        .map_err(|e| e.to_string())?;
    Ok(store)
}
