// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Prometheus metrics, registered in the default registry served by the
//! metrics listener.

use prometheus::{
    register_histogram_vec, register_int_counter, register_int_counter_vec, register_int_gauge,
    HistogramVec, IntCounter, IntCounterVec, IntGauge,
};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::OnceLock;

/// Whether the HTTP families carry the consumer (`--metrics-consumer-label`):
/// one series per consumer can be too many. Off, the label is empty.
pub static CONSUMER_LABEL: AtomicBool = AtomicBool::new(true);

/// The consumer label of a request by `consumer`.
pub fn consumer_label(consumer: Option<&str>) -> &str {
    match consumer {
        Some(c) if CONSUMER_LABEL.load(Ordering::Relaxed) => c,
        _ => "",
    }
}

/// The latency buckets: APISIX's default (1 ms to 60 s), in seconds, so a
/// quantile reads the same on either gateway.
pub const LATENCY_BUCKETS: [f64; 15] = [
    0.001, 0.002, 0.005, 0.01, 0.02, 0.05, 0.1, 0.2, 0.5, 1.0, 2.0, 5.0, 10.0, 30.0, 60.0,
];

/// The labels of the HTTP families, as APISIX's prometheus plugin names
/// them (route and service by ID).
const HTTP_LABELS: [&str; 4] = ["route", "service", "consumer", "node"];

pub struct Metrics {
    pub requests: IntCounterVec,
    pub latency: HistogramVec,
    /// APISIX's apisix_http_status: requests by code, route, service,
    /// consumer and node.
    pub http_status: IntCounterVec,
    /// APISIX's apisix_bandwidth, in bytes: type ingress (the request as
    /// read) or egress (the response as sent).
    pub bandwidth: IntCounterVec,
    /// APISIX's apisix_http_latency, in seconds: type request (all of it),
    /// upstream (the upstream's answer) or gateway (the rest).
    pub http_latency: HistogramVec,
    pub config_revision: IntGauge,
    pub control_plane_revision: IntGauge,
    pub config_reloads: IntCounterVec,
    pub tls_handshakes: IntCounterVec,
    pub tls_sni_misses: IntCounterVec,
    pub llm_prompt_tokens: IntCounterVec,
    pub llm_completion_tokens: IntCounterVec,
    pub llm_latency: HistogramVec,
    pub stream_connections: IntCounterVec,
    pub stream_active: IntGauge,
    pub stream_ports: IntGauge,
    pub logstore_records: IntCounterVec,
    pub logstore_uploads: IntCounterVec,
    pub logstore_upload_bytes: IntCounter,
    pub logstore_pending: IntGauge,
    pub logstore_batches: IntCounterVec,
    pub logstore_ingested: IntCounterVec,
    pub logstore_compactions: IntCounterVec,
    pub logstore_compacted_files: IntCounter,
    pub logstore_deleted_files: IntCounter,
    pub waf_requests: IntCounterVec,
    pub plan_decisions: IntCounterVec,
    pub callouts: IntCounterVec,
    pub callout_seconds: HistogramVec,
    pub scripts: IntCounterVec,
    pub script_seconds: HistogramVec,
    pub client_certs: IntCounterVec,
    pub revocation_fetches: IntCounterVec,
    pub geoip: IntCounterVec,
    pub geoip_reloads: IntCounterVec,
    pub client_ip_allowlist: IntCounterVec,
    pub hmac_signatures: IntCounterVec,
    pub response_body_discarded: IntCounterVec,
    pub response_body_size: HistogramVec,
    pub response_body_buffered: IntGauge,
}

pub fn metrics() -> &'static Metrics {
    static M: OnceLock<Metrics> = OnceLock::new();
    M.get_or_init(|| Metrics {
        requests: register_int_counter_vec!(
            "fuseone_gw_requests_total",
            "Requests handled, by route and status",
            &["route", "status"]
        )
        .unwrap(),
        latency: register_histogram_vec!(
            "fuseone_gw_request_duration_seconds",
            "Time from request received to response logged, by route",
            &["route"],
            vec![0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0]
        )
        .unwrap(),
        http_status: register_int_counter_vec!(
            "fuseone_gw_http_status_total",
            "HTTP requests, by code, route, service, consumer and node",
            &[
                "code",
                HTTP_LABELS[0],
                HTTP_LABELS[1],
                HTTP_LABELS[2],
                HTTP_LABELS[3]
            ]
        )
        .unwrap(),
        bandwidth: register_int_counter_vec!(
            "fuseone_gw_bandwidth_bytes_total",
            "HTTP traffic in bytes, by type (ingress, egress), route, service, consumer and node",
            &[
                "type",
                HTTP_LABELS[0],
                HTTP_LABELS[1],
                HTTP_LABELS[2],
                HTTP_LABELS[3]
            ]
        )
        .unwrap(),
        http_latency: register_histogram_vec!(
            "fuseone_gw_http_latency_seconds",
            "HTTP latency, by type (request, upstream, gateway), route, service, consumer and node",
            &[
                "type",
                HTTP_LABELS[0],
                HTTP_LABELS[1],
                HTTP_LABELS[2],
                HTTP_LABELS[3]
            ],
            LATENCY_BUCKETS.to_vec()
        )
        .unwrap(),
        config_revision: register_int_gauge!(
            "fuseone_gw_config_revision",
            "Revision of the configuration being served"
        )
        .unwrap(),
        control_plane_revision: register_int_gauge!(
            "fuseone_gw_control_plane_revision",
            "Control plane revision served (0: none, or not following a control plane)"
        )
        .unwrap(),
        config_reloads: register_int_counter_vec!(
            "fuseone_gw_config_reloads_total",
            "Configuration reload attempts, by result",
            &["result"]
        )
        .unwrap(),
        tls_handshakes: register_int_counter_vec!(
            "fuseone_gw_tls_handshakes_total",
            "Completed TLS handshakes, by protocol version and key exchange group \
             (X25519MLKEM768 is post-quantum)",
            &["version", "group"]
        )
        .unwrap(),
        tls_sni_misses: register_int_counter_vec!(
            "fuseone_gw_tls_sni_misses_total",
            "TLS handshakes refused because no certificate matches the SNI",
            &["reason"]
        )
        .unwrap(),
        llm_prompt_tokens: register_int_counter_vec!(
            "fuseone_gw_llm_prompt_tokens_total",
            "Prompt tokens used through the AI plugins, by route, instance, provider and model",
            &["route", "node", "provider", "model"]
        )
        .unwrap(),
        llm_completion_tokens: register_int_counter_vec!(
            "fuseone_gw_llm_completion_tokens_total",
            "Completion tokens used through the AI plugins, by route, instance, provider and model",
            &["route", "node", "provider", "model"]
        )
        .unwrap(),
        llm_latency: register_histogram_vec!(
            "fuseone_gw_llm_latency_seconds",
            "LLM answer time: to its end (total) and, for streams, to its first byte (ttft)",
            &["route", "node", "type"],
            vec![0.01, 0.05, 0.1, 0.25, 0.5, 1.0, 2.0, 5.0, 10.0, 30.0, 60.0]
        )
        .unwrap(),
        stream_connections: register_int_counter_vec!(
            "fuseone_gw_stream_connections_total",
            "Stream (TCP) connections handled, by route and result (proxied, \
             idle_timeout, refused, upstream_error, error, no_route)",
            &["route", "result"]
        )
        .unwrap(),
        stream_active: register_int_gauge!(
            "fuseone_gw_stream_active_connections",
            "Stream (TCP) connections being proxied"
        )
        .unwrap(),
        stream_ports: register_int_gauge!(
            "fuseone_gw_stream_route_ports",
            "Ports opened for stream routes (not counting --stream-listen)"
        )
        .unwrap(),
        logstore_records: register_int_counter_vec!(
            "fuseone_gw_logstore_records_total",
            "Access log records this data plane gave the log store, by result \
             (accepted: the log store kept them, dropped: the queue or the pending \
             cap was full, error: the log store refused them as malformed)",
            &["result"]
        )
        .unwrap(),
        logstore_uploads: register_int_counter_vec!(
            "fuseone_gw_logstore_uploads_total",
            "Uploads to the bucket (fuseone-gw logs), by result (ok, error)",
            &["result"]
        )
        .unwrap(),
        logstore_upload_bytes: register_int_counter!(
            "fuseone_gw_logstore_upload_bytes_total",
            "Bytes of Parquet uploaded by the log store"
        )
        .unwrap(),
        logstore_pending: register_int_gauge!(
            "fuseone_gw_logstore_pending_records",
            "Access log records waiting: in a data plane, to be sent to the log store; \
             in the log store, in its write-ahead logs to be uploaded"
        )
        .unwrap(),
        logstore_batches: register_int_counter_vec!(
            "fuseone_gw_logstore_batches_total",
            "Batches of access log records this data plane sent to the log store, \
             by result (ok, error: to be sent again, refused: malformed, dropped)",
            &["result"]
        )
        .unwrap(),
        logstore_ingested: register_int_counter_vec!(
            "fuseone_gw_logstore_ingested_records_total",
            "Records the log store (fuseone-gw logs) received from data planes, by \
             result (accepted: synced to its write-ahead log, refused)",
            &["result"]
        )
        .unwrap(),
        logstore_compactions: register_int_counter_vec!(
            "fuseone_gw_logstore_compactions_total",
            "Compaction passes over the bucket (fuseone-gw logs), by result (ok, error)",
            &["result"]
        )
        .unwrap(),
        logstore_compacted_files: register_int_counter!(
            "fuseone_gw_logstore_compacted_files_total",
            "Small log files merged into larger ones by the compactor"
        )
        .unwrap(),
        logstore_deleted_files: register_int_counter!(
            "fuseone_gw_logstore_deleted_files_total",
            "Log files deleted by the compactor after they were replaced"
        )
        .unwrap(),
        waf_requests: register_int_counter_vec!(
            "fuseone_gw_waf_requests_total",
            "Requests the WAF inspected, by profile and verdict: pass, detected \
             (rules matched, let through) or blocked",
            &["profile", "verdict"]
        )
        .unwrap(),
        plan_decisions: register_int_counter_vec!(
            "fuseone_gw_plan_decisions_total",
            "Decisions on calls to APIs under plans, by environment, API, plan \
             (empty before one is selected) and decision: allow, deny_auth, \
             deny_filter, deny_closed, unavailable or preflight",
            &["environment", "api", "plan", "decision"]
        )
        .unwrap(),
        callouts: register_int_counter_vec!(
            "fuseone_gw_callout_total",
            "http-callout calls, by route and outcome: ok, rejected, failed \
             (the request was answered) or failed_ignored (it went on)",
            &["route", "outcome"]
        )
        .unwrap(),
        hmac_signatures: register_int_counter_vec!(
            "fuseone_gw_hmac_signature_total",
            "hmac-signature checks, by route and outcome: ok, missing, \
             malformed, invalid, stale or too_large",
            &["route", "outcome"]
        )
        .unwrap(),
        client_certs: register_int_counter_vec!(
            "fuseone_gw_client_cert_total",
            "client-cert checks, by route and outcome: ok, missing, invalid, \
             untrusted_source, untrusted, expired, blocked, mismatch, revoked, \
             revocation_unavailable, unbound or too_large",
            &["route", "outcome"]
        )
        .unwrap(),
        revocation_fetches: register_int_counter_vec!(
            "fuseone_gw_revocation_fetch_total",
            "CRL and OCSP answers client-cert used, by mode and source: \
             fetched, cached or failed",
            &["mode", "source"]
        )
        .unwrap(),
        scripts: register_int_counter_vec!(
            "fuseone_gw_script_total",
            "script plugin calls, by route, phase and outcome: ok, responded, \
             error, timeout or memory",
            &["route", "phase", "outcome"]
        )
        .unwrap(),
        client_ip_allowlist: register_int_counter_vec!(
            "fuseone_gw_client_ip_allowlist_total",
            "client-ip-allowlist checks, by route and outcome: ok, unknown_allowed, \
             preflight, forbidden, unknown_client, mismatch, no_client_id, \
             unsupported_grant, invalid_request or too_large",
            &["route", "outcome"]
        )
        .unwrap(),
        geoip: register_int_counter_vec!(
            "fuseone_gw_geoip_restriction_total",
            "geoip-restriction checks, by route and outcome: ok, unknown_allowed, \
             unknown or denied",
            &["route", "outcome"]
        )
        .unwrap(),
        geoip_reloads: register_int_counter_vec!(
            "fuseone_gw_geoip_reload_total",
            "GeoIP database reloads after its file changed, by outcome: ok or failed",
            &["outcome"]
        )
        .unwrap(),
        script_seconds: register_histogram_vec!(
            "fuseone_gw_script_duration_seconds",
            "Time script plugin calls took, by route and phase",
            &["route", "phase"],
            vec![0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.05, 0.25, 1.0]
        )
        .unwrap(),
        callout_seconds: register_histogram_vec!(
            "fuseone_gw_callout_duration_seconds",
            "Time http-callout calls took, by route",
            &["route"],
            vec![0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0]
        )
        .unwrap(),
        response_body_discarded: register_int_counter_vec!(
            "fuseone_gw_response_body_discarded_total",
            "Response bodies the transforming filters (data-masking, xml-json, \
             response-rewrite, script) discarded, by reason: unsupported_encoding, \
             too_large, decoded_too_large or undecodable",
            &["reason"]
        )
        .unwrap(),
        response_body_size: register_histogram_vec!(
            "fuseone_gw_response_body_size_bytes",
            "Sizes of the response bodies the filters buffered: received (as buffered, \
             at most the limit and one byte) and decoded (compressed bodies, once decoded)",
            &["stage"],
            vec![1024.0, 16384.0, 262144.0, 1048576.0, 4194304.0, 16777216.0, 67108864.0]
        )
        .unwrap(),
        response_body_buffered: register_int_gauge!(
            "fuseone_gw_response_body_buffered_bytes",
            "Bytes of upstream response bodies held for the filters right now, all \
             requests together"
        )
        .unwrap(),
    })
}
