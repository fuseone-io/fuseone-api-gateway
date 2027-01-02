// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Configuration sources. Each source produces a full snapshot; the watcher
//! compiles a new revision only when the snapshot changed and swaps it in
//! atomically, so requests in flight keep the revision they started with.
//!
//! Sources:
//! - a JSON snapshot file;
//! - the APISIX Admin API, polled, to run side by side with APISIX on the
//!   same routes;
//! - the control plane: a gRPC stream of the environment's configuration,
//!   kept in Postgres (see `controlplane`).

use crate::config::{parse_admin_list, Snapshot};
use crate::controlplane::{self, ControlPlane};
use crate::engine::{compile, Compiled};
use crate::metrics::metrics;
use crate::secrets::Resolver;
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
    ControlPlane(ControlPlane),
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
                            let status = resp.status();
                            let body = resp.text().await.unwrap_or_default();
                            // APISIX without stream_proxy has no stream routes.
                            if resource == "stream_routes" && stream_disabled(status, &body) {
                                return Ok(serde_json::json!({"list": []}));
                            }
                            return Err(format!("{resource}: HTTP {status}"));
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
                    secrets,
                    protos,
                    stream_routes,
                ) = tokio::try_join!(
                    get("routes"),
                    get("services"),
                    get("upstreams"),
                    get("consumers"),
                    get("plugin_configs"),
                    get("global_rules"),
                    get("consumer_groups"),
                    get("plugin_metadata"),
                    get("secrets"),
                    get("protos"),
                    get("stream_routes")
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
                    secrets: parse_admin_list(&secrets)?,
                    // The Admin API never returns private keys: certificates
                    // come from --tls-cert-dir.
                    ssls: Vec::new(),
                    // Not an APISIX resource.
                    platform_flows: Vec::new(),
                    waf_profiles: Vec::new(),
                    lists: Vec::new(),
                    protos: parse_admin_list(&protos)?,
                    stream_routes: parse_admin_list(&stream_routes)?,
                    ..Snapshot::default()
                })
            }
            Source::ControlPlane(_) => Err("the control plane streams, it is not polled".into()),
        }
    }
}

/// What APISIX answers for stream routes when its stream proxy is off.
fn stream_disabled(status: reqwest::StatusCode, body: &str) -> bool {
    status == reqwest::StatusCode::BAD_REQUEST && body.contains("stream mode is disabled")
}

pub type Store = Arc<ArcSwap<Compiled>>;

/// What the gateway adds to and removes from every snapshot, whatever its
/// source: the certificates of the certificate directory, read with each
/// snapshot so that their changes go through the same compile-and-swap, and
/// the skipped plugins, and the values of secret references.
pub(crate) struct Compose {
    pub(crate) cert_dir: Option<PathBuf>,
    pub(crate) skip_plugins: Vec<String>,
    pub(crate) secrets: Resolver,
}

impl Compose {
    pub(crate) async fn apply(&self, mut snapshot: Snapshot) -> Result<Snapshot, String> {
        if let Some(dir) = &self.cert_dir {
            let dir = dir.clone();
            let ssls = tokio::task::spawn_blocking(move || tls::load_dir(&dir))
                .await
                .map_err(|e| e.to_string())??;
            snapshot.ssls.extend(ssls);
        }
        snapshot.remove_plugins(&self.skip_plugins);
        for problem in crate::lists::before_secrets(&mut snapshot) {
            warn!("{problem}: its references are refused");
        }
        self.secrets.resolve(&mut snapshot).await;
        Ok(snapshot)
    }
}

pub(crate) fn publish(store: &Store, snapshot: &Snapshot, revision: u64) {
    publish_with(store, snapshot, revision, |_| {});
}

/// As `publish`, with `prepare` run on the build before any call sees it
/// (what it holds, such as a lease, is there from the first call on).
pub(crate) fn publish_with(
    store: &Store,
    snapshot: &Snapshot,
    revision: u64,
    prepare: impl FnOnce(&Compiled),
) {
    let compiled = compile(snapshot, revision);
    for w in &compiled.warnings {
        warn!("config revision {revision}: {w}");
    }
    info!(
        "serving config revision {revision} ({} routes)",
        compiled.routes.len()
    );
    prepare(&compiled);
    store.store(Arc::new(compiled));
    metrics().config_revision.set(revision as i64);
}

/// Loads the first snapshot, then follows the source in a background thread.
/// Fails when the first load fails, so a misconfigured gateway does not
/// start serving 404 for everything. `interval` is how often a polled source,
/// and the certificate directory, are read again.
pub fn start(
    source: Source,
    cert_dir: Option<PathBuf>,
    skip_plugins: Vec<String>,
    interval: Duration,
) -> Result<Store, String> {
    let compose = Compose {
        cert_dir,
        skip_plugins,
        secrets: Resolver::default(),
    };
    match source {
        Source::ControlPlane(cp) => controlplane::start(cp, compose, interval),
        source => poll(source, compose, interval),
    }
}

fn poll(source: Source, compose: Compose, interval: Duration) -> Result<Store, String> {
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .map_err(|e| e.to_string())?;
    let http = reqwest::Client::builder()
        .timeout(Duration::from_secs(10))
        .build()
        .map_err(|e| e.to_string())?;
    let fetch = move |rt: &tokio::runtime::Runtime| {
        rt.block_on(async { compose.apply(source.fetch(&http).await?).await })
    };
    let first = fetch(&rt)?;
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
                match fetch(&rt) {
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn apisix_without_stream_proxy_has_no_stream_routes() {
        let body = r#"{"error_msg":"stream mode is disabled, can not add stream routes"}"#;
        assert!(stream_disabled(reqwest::StatusCode::BAD_REQUEST, body));
        assert!(!stream_disabled(reqwest::StatusCode::BAD_REQUEST, "{}"));
        assert!(!stream_disabled(reqwest::StatusCode::UNAUTHORIZED, body));
    }
}
