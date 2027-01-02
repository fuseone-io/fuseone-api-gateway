// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

use clap::Parser;
use fuseone_gw::controlplane::{CacheStart, ControlPlane};
use fuseone_gw::deadline::WithHeaderDeadline;
use fuseone_gw::dns::DnsCache;
use fuseone_gw::provider::{self, Source};
use fuseone_gw::proxy::Gateway;
use fuseone_gw::tls::{normalize_sni, CertResolver};
use pingora::apps::HttpServerOptions;
use pingora::listeners::tls::TlsSettings;
use pingora::server::configuration::ServerConf;
use pingora::server::Server;
use pingora::services::listening::Service;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

/// FuseOne API Gateway data plane (proof of concept on Pingora).
#[derive(Parser, Debug)]
#[command(version)]
struct Args {
    #[command(subcommand)]
    command: Option<Command>,

    /// JSON snapshot with routes, services, upstreams and consumers.
    #[arg(long, env = "FUSEONE_GW_CONFIG", conflicts_with_all = ["admin_url", "control_plane"])]
    config: Option<PathBuf>,

    /// APISIX Admin API to read the configuration from, e.g. http://apisix:9180.
    #[arg(
        long,
        env = "FUSEONE_GW_ADMIN_URL",
        requires = "admin_key",
        conflicts_with = "control_plane"
    )]
    admin_url: Option<String>,

    /// APISIX Admin API key.
    #[arg(long, env = "FUSEONE_GW_ADMIN_KEY")]
    admin_key: Option<String>,

    /// Control plane to stream the configuration from, host:port. The data
    /// plane is known by its certificate (`control-plane dp issue`).
    #[arg(
        long,
        env = "FUSEONE_GW_CONTROL_PLANE",
        requires_all = ["control_plane_ca", "control_plane_cert", "control_plane_key"]
    )]
    control_plane: Option<String>,

    /// The control plane's CA certificate, the only one trusted for it.
    #[arg(long, env = "FUSEONE_GW_CONTROL_PLANE_CA")]
    control_plane_ca: Option<PathBuf>,

    /// This data plane's certificate.
    #[arg(long, env = "FUSEONE_GW_CONTROL_PLANE_CERT")]
    control_plane_cert: Option<PathBuf>,

    /// This data plane's private key.
    #[arg(long, env = "FUSEONE_GW_CONTROL_PLANE_KEY")]
    control_plane_key: Option<PathBuf>,

    /// Name the control plane's certificate must carry (default: the host of
    /// --control-plane).
    #[arg(long, env = "FUSEONE_GW_CONTROL_PLANE_SERVER_NAME")]
    control_plane_server_name: Option<String>,

    /// File keeping the last configuration received, served at startup when
    /// the control plane is unreachable.
    #[arg(long, env = "FUSEONE_GW_CONTROL_PLANE_CACHE")]
    control_plane_cache: Option<PathBuf>,

    /// How long to wait for the control plane at startup before falling back
    /// to the cache, in seconds.
    #[arg(
        long,
        env = "FUSEONE_GW_CONTROL_PLANE_STARTUP_TIMEOUT_SECS",
        default_value_t = 30
    )]
    control_plane_startup_timeout_secs: u64,

    /// What a start does with the cache when no snapshot from the control
    /// plane could be applied before the startup timeout: `serve` it, or
    /// `refuse` to start (the cache is migrated, never served). Only a
    /// gateway that refuses takes the traffic of APIs adhered to their
    /// plans: its streams tell the control plane so.
    #[arg(
        long,
        env = "FUSEONE_GW_CONTROL_PLANE_CACHE_START",
        value_enum,
        default_value_t = CacheStart::Serve
    )]
    control_plane_cache_start: CacheStart,

    /// Proxy listener.
    #[arg(long, env = "FUSEONE_GW_LISTEN", default_value = "0.0.0.0:9080")]
    listen: String,

    /// HTTPS listener (TLS 1.2+, HTTP/2 and HTTP/1.1), e.g. 0.0.0.0:9443.
    #[arg(long, env = "FUSEONE_GW_LISTEN_TLS")]
    listen_tls: Option<String>,

    /// Directory of <name>.crt / <name>.key pairs, watched for changes. The
    /// certificate's DNS names are its SNIs.
    #[arg(long, env = "FUSEONE_GW_TLS_CERT_DIR")]
    tls_cert_dir: Option<PathBuf>,

    /// TLS key exchange groups, most preferred first. The default prefers the
    /// post-quantum hybrid X25519MLKEM768.
    #[arg(long, env = "FUSEONE_GW_TLS_GROUPS", default_value = fuseone_gw::tls::DEFAULT_GROUPS)]
    tls_groups: String,

    /// SNI assumed when a client sends none.
    #[arg(long, env = "FUSEONE_GW_TLS_FALLBACK_SNI")]
    tls_fallback_sni: Option<String>,

    /// Prometheus metrics listener.
    #[arg(
        long,
        env = "FUSEONE_GW_METRICS_LISTEN",
        default_value = "127.0.0.1:9091"
    )]
    metrics_listen: String,

    /// Whether the HTTP metrics carry the consumer: off, one series per
    /// consumer is no more (its label is empty).
    #[arg(
        long,
        env = "FUSEONE_GW_METRICS_CONSUMER_LABEL",
        default_value_t = true,
        action = clap::ArgAction::Set
    )]
    metrics_consumer_label: bool,

    /// How often to check the configuration source for changes.
    #[arg(long, env = "FUSEONE_GW_RELOAD_INTERVAL_MS", default_value_t = 1000)]
    reload_interval_ms: u64,

    /// Seconds a client has to send a request's headers, from the
    /// connection or from the request's first byte (nginx's
    /// `client_header_timeout`).
    #[arg(
        long,
        env = "FUSEONE_GW_CLIENT_HEADER_TIMEOUT_SECS",
        default_value_t = 60
    )]
    client_header_timeout_secs: u64,

    /// Seconds an idle kept-alive client connection stays open (nginx's
    /// `keepalive_timeout`; HTTP/2 connections too).
    #[arg(long, env = "FUSEONE_GW_KEEPALIVE_TIMEOUT_SECS", default_value_t = 60)]
    keepalive_timeout_secs: u64,

    /// Seconds the gateway waits on SIGTERM before it exits: it stops
    /// accepting connections at once, and the requests under way have this
    /// long to finish. Pingora waits the whole period, even with nothing
    /// left to finish, so keep it under the orchestrator's kill timeout
    /// (Kubernetes' terminationGracePeriodSeconds, 30 s by default); with
    /// --log-store, the records waiting are sent after it, for up to 10 s.
    #[arg(long, env = "FUSEONE_GW_SHUTDOWN_GRACE_SECS", default_value_t = 300)]
    shutdown_grace_secs: u64,

    /// How long the gateway waits on an upstream to connect, to take a write
    /// and between two reads, when the upstream sets no `timeout` (nginx's
    /// `proxy_connect_timeout`, `proxy_send_timeout`, `proxy_read_timeout`).
    #[arg(long, env = "FUSEONE_GW_UPSTREAM_TIMEOUT_SECS", default_value_t = 60,
          value_parser = clap::value_parser!(u64).range(1..))]
    upstream_timeout_secs: u64,

    /// SecLang rule file of the web application firewall, such as one that
    /// includes the OWASP Core Rule Set: what the WAF profiles of the
    /// configuration tune and run, on the routes bound to them. Without it,
    /// routes bound to a profile are not served.
    #[arg(long, env = "FUSEONE_GW_WAF_RULES")]
    waf_rules: Option<PathBuf>,

    /// A MaxMind database (`.mmdb`: GeoLite2 or GeoIP2, City or Country) for
    /// the geoip-restriction plugin and the `geoip_*` variables. It is read
    /// again when the file changes (checked every minute). With
    /// --control-plane and without this, the database is the control plane's.
    #[arg(long, env = "FUSEONE_GW_GEOIP_DATABASE")]
    geoip_database: Option<PathBuf>,

    /// File the WAF writes its error log to: one line per logged rule match,
    /// after the request's X-CRS-Test marker (for the CRS test runner).
    #[arg(long, env = "FUSEONE_GW_WAF_ERROR_LOG")]
    waf_error_log: Option<PathBuf>,

    /// Requests an HTTP/1.1 client connection serves before it is closed
    /// (nginx's `keepalive_requests`). HTTP/2 connections are not limited.
    #[arg(long, env = "FUSEONE_GW_KEEPALIVE_REQUESTS", default_value_t = 1000)]
    keepalive_requests: u32,

    /// How long resolved upstream names are cached, in seconds.
    #[arg(long, env = "FUSEONE_GW_DNS_TTL_SECS", default_value_t = 10)]
    dns_ttl_secs: u64,

    /// Let idle worker threads steal tasks from busy ones (tokio work-stealing).
    /// Off by default: each thread runs its own runtime, like nginx workers,
    /// which measured 20-40% faster in bench/.
    #[arg(long, env = "FUSEONE_GW_WORK_STEALING", default_value_t = false, action = clap::ArgAction::Set)]
    work_stealing: bool,
    /// Accept HTTP/2 without TLS (h2c, prior knowledge) on `--listen`, next
    /// to HTTP/1.1, as APISIX's `http2 on`: gRPC clients use it. The TLS
    /// listener negotiates HTTP/2 by ALPN either way.
    #[arg(long, env = "FUSEONE_GW_HTTP2", default_value_t = true, action = clap::ArgAction::Set)]
    http2: bool,

    /// Proxies (addresses or CIDRs, comma-separated) in front of the gateway,
    /// e.g. a TLS-terminating load balancer, an ingress, a CDN: their
    /// X-Forwarded-Proto is believed (as APISIX's `apisix.trusted_addresses`),
    /// and with --real-ip-header the client they name. By default no client
    /// is trusted.
    #[arg(long, env = "FUSEONE_GW_TRUSTED_ADDRESSES", value_delimiter = ',')]
    trusted_addresses: Vec<String>,

    /// The header in which the --trusted-addresses name the client
    /// (X-Forwarded-For, X-Real-IP, CF-Connecting-IP, True-Client-IP...). It
    /// becomes the client address as the request comes in, before the route
    /// is chosen: routes' `remote_addrs` and `vars`, platform flows, the WAF,
    /// plugins and logs see it. X-Forwarded-For is read right to left, past
    /// the trusted proxies. Not set: the connection's address.
    #[arg(
        long,
        env = "FUSEONE_GW_REAL_IP_HEADER",
        requires = "trusted_addresses"
    )]
    real_ip_header: Option<String>,

    /// Plugins (comma-separated) to drop from the configuration before it is
    /// compiled, wherever they appear. For a shadow gateway that reads the
    /// same config as the primary, e.g. `proxy-mirror`, so it does not mirror
    /// traffic to itself.
    #[arg(long, env = "FUSEONE_GW_SKIP_PLUGINS", value_delimiter = ',')]
    skip_plugins: Vec<String>,

    /// Route URIs take parameters (`/users/:id`), as APISIX's router
    /// `radixtree_uri_with_parameter`; otherwise `:` is a plain character,
    /// as with APISIX's default router. `*` patterns work either way.
    #[arg(long, env = "FUSEONE_GW_URI_PARAMS")]
    uri_params: bool,

    /// The response cache zones, as JSON: APISIX's `apisix.proxy_cache` block,
    /// e.g. `{"cache_ttl":"10s","zones":[{"name":"memory_cache",
    /// "memory_size":"50m"}]}`. A zone with `disk_path`, `cache_levels` and
    /// `disk_size` is on disk. Default: APISIX's zones `disk_cache_one`
    /// (on disk, /tmp/disk_cache_one) and `memory_cache`.
    #[arg(long, env = "FUSEONE_GW_PROXY_CACHE")]
    proxy_cache: Option<String>,

    /// Worker threads (default: number of CPUs).
    #[arg(long, env = "FUSEONE_GW_THREADS")]
    threads: Option<usize>,

    /// Ports stream (TCP) routes may open, e.g. `9100-9199,5432`. A port of
    /// this set is listened on while a stream route names it in
    /// `server_port`, and closed when no route does; no restart needed.
    #[arg(long, env = "FUSEONE_GW_STREAM_PORTS")]
    stream_ports: Option<String>,

    /// Address the stream route ports are opened on.
    #[arg(long, env = "FUSEONE_GW_STREAM_BIND", default_value = "0.0.0.0")]
    stream_bind: std::net::IpAddr,

    /// Stream listeners always open (`0.0.0.0:9100,...`). They also take
    /// stream routes that name no port.
    #[arg(long, env = "FUSEONE_GW_STREAM_LISTEN", value_delimiter = ',')]
    stream_listen: Vec<String>,

    /// Stream ports that terminate TLS, with the certificates of the
    /// configuration chosen by SNI; routes may match by `sni`.
    #[arg(long, env = "FUSEONE_GW_STREAM_TLS_PORTS")]
    stream_tls_ports: Option<String>,

    /// Stream ports that read the SNI of the ClientHello and pass TLS
    /// through encrypted. A port in both lists does what its route says
    /// (`tls_passthrough`).
    #[arg(long, env = "FUSEONE_GW_STREAM_PASSTHROUGH_PORTS")]
    stream_passthrough_ports: Option<String>,

    /// Ports stream routes may open for UDP, as `--stream-ports` for TCP. A
    /// port may be in both.
    #[arg(long, env = "FUSEONE_GW_STREAM_UDP_PORTS")]
    stream_udp_ports: Option<String>,

    /// UDP stream listeners always open (`0.0.0.0:5353,...`). They also take
    /// stream routes that name no port.
    #[arg(long, env = "FUSEONE_GW_STREAM_UDP_LISTEN", value_delimiter = ',')]
    stream_udp_listen: Vec<String>,

    /// Send a record of each request and stream connection to this log
    /// store (`fuseone-gw logs serve --wal-dir ...`), `http(s)://host:port`.
    /// The data plane keeps nothing on disk and holds no bucket credentials.
    #[arg(long, env = "FUSEONE_GW_LOG_STORE")]
    log_store: Option<String>,

    /// Bearer token the log store expects (its --ingest-token).
    #[arg(long, env = "FUSEONE_GW_LOG_STORE_TOKEN")]
    log_store_token: Option<String>,

    /// Environment the records are filed under.
    #[arg(
        long,
        env = "FUSEONE_GW_LOG_STORE_ENVIRONMENT",
        default_value = "default"
    )]
    log_store_environment: String,

    /// Longest a record waits before its batch is sent, in milliseconds.
    #[arg(long, env = "FUSEONE_GW_LOG_STORE_BATCH_MS", default_value_t = 1000)]
    log_store_batch_ms: u64,

    /// Megabytes of records waiting (while the log store cannot be reached)
    /// past which new records are dropped.
    #[arg(
        long,
        env = "FUSEONE_GW_LOG_STORE_MAX_PENDING_MB",
        default_value_t = 64
    )]
    log_store_max_pending_mb: u64,
}

#[derive(clap::Subcommand, Debug)]
enum Command {
    /// The log store's own process: it takes the data planes' records
    /// (--wal-dir), keeps them in a bucket, answers queries over HTTP and
    /// compacts the bucket.
    Logs {
        #[command(subcommand)]
        role: LogsRole,
    },
}

#[derive(clap::Subcommand, Debug)]
enum LogsRole {
    /// Take the data planes' records (with --wal-dir), answer queries over
    /// HTTP, and compact (unless --no-compact).
    Serve(LogsServe),
    /// Only compact.
    Compact(LogsCommon),
}

#[derive(clap::Args, Debug)]
struct LogsServe {
    #[command(flatten)]
    common: LogsCommon,

    /// Query API listener.
    #[arg(long, env = "FUSEONE_GW_LOGS_LISTEN", default_value = "0.0.0.0:9095")]
    listen: String,

    /// Bearer token callers must send (the console's backend).
    #[arg(long, env = "FUSEONE_GW_LOGS_TOKEN")]
    token: Option<String>,

    /// Environment of queries that name none.
    #[arg(long, env = "FUSEONE_GW_LOGS_ENVIRONMENT", default_value = "default")]
    environment: String,

    /// Widest time range of a query, in hours.
    #[arg(long, env = "FUSEONE_GW_LOGS_MAX_RANGE_HOURS", default_value_t = 168)]
    max_range_hours: u64,

    /// Directory of the write-ahead logs (one per environment): with it, the
    /// data planes' records are taken on POST /v1/ingest and wait there,
    /// safe from a crash, until their file is uploaded. Keep it on a
    /// persistent volume (a StatefulSet's).
    #[arg(long, env = "FUSEONE_GW_LOGS_WAL_DIR")]
    wal_dir: Option<PathBuf>,

    /// Bearer token the data planes must send (their --log-store-token).
    #[arg(long, env = "FUSEONE_GW_LOGS_INGEST_TOKEN")]
    ingest_token: Option<String>,

    /// This process's name in the files' metadata (default: the host name).
    #[arg(long, env = "FUSEONE_GW_LOGS_INSTANCE")]
    instance: Option<String>,

    /// Longest a record waits before its file is uploaded, in seconds.
    #[arg(long, env = "FUSEONE_GW_LOGS_FLUSH_SECS", default_value_t = 60)]
    flush_secs: u64,

    /// Pending megabytes (per environment) that trigger an upload before
    /// the interval.
    #[arg(long, env = "FUSEONE_GW_LOGS_FLUSH_MB", default_value_t = 64)]
    flush_mb: u64,

    /// Pending megabytes (per environment) past which batches are refused
    /// (while the bucket cannot be reached); the data planes send them again.
    #[arg(long, env = "FUSEONE_GW_LOGS_MAX_PENDING_MB", default_value_t = 1024)]
    max_pending_mb: u64,

    /// Do not compact: another process does.
    #[arg(long, env = "FUSEONE_GW_LOGS_NO_COMPACT", default_value_t = false, action = clap::ArgAction::Set, num_args = 0..=1, default_missing_value = "true")]
    no_compact: bool,
}

#[derive(clap::Args, Debug)]
struct LogsCommon {
    /// The bucket: `s3://bucket/prefix` (S3 and compatibles; endpoint and
    /// keys from the AWS_* variables), `gs://...`, `az://...`, or a local
    /// directory.
    #[arg(long, env = "FUSEONE_GW_LOGS_STORE")]
    store: String,

    /// Metrics listener.
    #[arg(
        long,
        env = "FUSEONE_GW_METRICS_LISTEN",
        default_value = "127.0.0.1:9091"
    )]
    metrics_listen: String,

    /// Environments to compact (default: every one in the bucket).
    #[arg(
        long,
        env = "FUSEONE_GW_LOGS_COMPACT_ENVIRONMENTS",
        value_delimiter = ','
    )]
    compact_environments: Vec<String>,

    /// Seconds between compaction passes.
    #[arg(
        long,
        env = "FUSEONE_GW_LOGS_COMPACT_INTERVAL_SECS",
        default_value_t = 300
    )]
    compact_interval_secs: u64,

    /// Hours looked back at by each pass.
    #[arg(
        long,
        env = "FUSEONE_GW_LOGS_COMPACT_LOOKBACK_HOURS",
        default_value_t = 48
    )]
    compact_lookback_hours: u64,

    /// Minutes after an hour ends before it is compacted (late records).
    #[arg(
        long,
        env = "FUSEONE_GW_LOGS_COMPACT_SETTLE_MINS",
        default_value_t = 60
    )]
    compact_settle_mins: u64,

    /// Size, in MB, compacted files are cut at.
    #[arg(long, env = "FUSEONE_GW_LOGS_COMPACT_TARGET_MB", default_value_t = 128)]
    compact_target_mb: u64,

    /// Minutes replaced files are kept for queries reading them.
    #[arg(
        long,
        env = "FUSEONE_GW_LOGS_COMPACT_DELETE_AFTER_MINS",
        default_value_t = 10
    )]
    compact_delete_after_mins: u64,
}

impl LogsCommon {
    fn compactor(
        &self,
        bucket: fuseone_gw::logstore::bucket::Bucket,
    ) -> fuseone_gw::logstore::serve::Compactor {
        let mins = |m: u64| Duration::from_secs(m * 60);
        fuseone_gw::logstore::serve::Compactor {
            bucket,
            config: fuseone_gw::logstore::compact::Config {
                environments: self.compact_environments.clone(),
                lookback: mins(self.compact_lookback_hours * 60),
                settle: mins(self.compact_settle_mins),
                target_bytes: self.compact_target_mb.max(1) << 20,
                delete_after: mins(self.compact_delete_after_mins),
                ..Default::default()
            },
            interval: Duration::from_secs(self.compact_interval_secs.max(10)),
        }
    }
}

/// `fuseone-gw logs serve|compact`.
fn logs(role: LogsRole) -> ! {
    use fuseone_gw::logstore::bucket;
    let common = match &role {
        LogsRole::Serve(s) => &s.common,
        LogsRole::Compact(c) => c,
    };
    let bucket = bucket::open(&common.store).unwrap_or_else(|e| fail(&format!("--store: {e}")));
    let mut server = Server::new_with_opt_and_conf(
        None,
        ServerConf {
            threads: 2,
            pid_file: format!("/tmp/fuseone-gw-logs-{}.pid", std::process::id()),
            upgrade_sock: format!("/tmp/fuseone-gw-logs-{}-upgrade.sock", std::process::id()),
            grace_period_seconds: Some(5),
            graceful_shutdown_timeout_seconds: Some(5),
            ..Default::default()
        },
    );
    server.bootstrap();
    let compact = match &role {
        LogsRole::Serve(s) => !s.no_compact,
        LogsRole::Compact(_) => true,
    };
    if compact {
        server.add_service(pingora::services::background::background_service(
            "logs compactor",
            common.compactor(bucket.clone()),
        ));
    }
    if let LogsRole::Serve(s) = &role {
        let ingest = s.wal_dir.as_ref().map(|dir| {
            use fuseone_gw::logstore::ingest;
            let mut c = ingest::Config::new(dir);
            c.instance = s
                .instance
                .clone()
                .unwrap_or_else(|| fuseone_gw::plugins::observability::hostname().to_string());
            c.flush_interval = Duration::from_secs(s.flush_secs.max(1));
            c.flush_bytes = s.flush_mb.max(1) << 20;
            c.max_pending_bytes = s.max_pending_mb.max(1) << 20;
            let i = ingest::Ingest::open(c, bucket.clone()).unwrap_or_else(|e| fail(&e));
            Arc::new(i)
        });
        if let Some(i) = &ingest {
            if s.ingest_token.is_none() {
                log::warn!(
                    "logs: no --ingest-token: anyone reaching {} can send records",
                    s.listen
                );
            }
            server.add_service(pingora::services::background::background_service(
                "logs ingest",
                fuseone_gw::logstore::ingest::Shutdown(i.clone()),
            ));
            log::info!(
                "logs: taking records on {}/v1/ingest, write-ahead logs in {}",
                s.listen,
                s.wal_dir
                    .as_ref()
                    .map(|d| d.display().to_string())
                    .unwrap_or_default()
            );
        }
        if s.token.is_none() {
            log::warn!(
                "logs: no --token: the query API is open to whoever reaches {}",
                s.listen
            );
        }
        let mut api = Service::new(
            "logs api".to_string(),
            fuseone_gw::logstore::serve::Api {
                bucket: bucket.clone(),
                token: s.token.clone(),
                environment: s.environment.clone(),
                max_range: Duration::from_secs(s.max_range_hours.max(1) * 3600),
                ingest,
                ingest_token: s.ingest_token.clone(),
            },
        );
        api.add_tcp(&s.listen);
        server.add_service(api);
        log::info!("logs: serving {} on {}", bucket.url, s.listen);
    }
    let mut prom = pingora_prometheus::prometheus_http_service();
    prom.add_tcp(&common.metrics_listen);
    server.add_service(prom);
    server.run_forever();
}

#[cfg(all(feature = "jemalloc", feature = "mimalloc"))]
compile_error!("choose one allocator feature: jemalloc or mimalloc");

#[cfg(feature = "jemalloc")]
#[global_allocator]
static GLOBAL: tikv_jemallocator::Jemalloc = tikv_jemallocator::Jemalloc;

#[cfg(feature = "mimalloc")]
#[global_allocator]
static GLOBAL: mimalloc::MiMalloc = mimalloc::MiMalloc;

fn fail(message: &str) -> ! {
    eprintln!("{message}");
    std::process::exit(2);
}

fn main() {
    env_logger::Builder::from_env(env_logger::Env::default().default_filter_or("info")).init();
    let args = Args::parse();
    if let Some(Command::Logs { role }) = args.command {
        logs(role);
    }

    if args.control_plane_cache_start == CacheStart::Refuse && args.control_plane.is_none() {
        fail("--control-plane-cache-start=refuse needs --control-plane");
    }
    let source = match (
        &args.config,
        &args.admin_url,
        &args.admin_key,
        &args.control_plane,
    ) {
        (Some(path), _, _, _) => Source::File(path.clone()),
        (None, Some(url), Some(key), _) => Source::AdminApi {
            url: url.clone(),
            key: key.clone(),
        },
        (None, None, _, Some(endpoint)) => Source::ControlPlane(ControlPlane {
            endpoint: endpoint.clone(),
            server_name: args.control_plane_server_name.clone(),
            // clap enforces these three with --control-plane.
            ca: args.control_plane_ca.clone().unwrap_or_default(),
            cert: args.control_plane_cert.clone().unwrap_or_default(),
            key: args.control_plane_key.clone().unwrap_or_default(),
            groups: args.tls_groups.clone(),
            cache: args.control_plane_cache.clone(),
            startup_timeout: Duration::from_secs(args.control_plane_startup_timeout_secs),
            report_timeout: fuseone_gw::controlplane::REPORT_TIMEOUT,
            // a file of its own wins over the control plane's database
            geoip: args.geoip_database.is_none(),
            cache_start: args.control_plane_cache_start,
            // Not announced until calls to adhered APIs are decided here.
            plans: false,
        }),
        _ => {
            eprintln!(
                "one of --config, --admin-url with --admin-key, or --control-plane is required"
            );
            std::process::exit(2);
        }
    };
    fuseone_gw::router::set_uri_params(args.uri_params);
    let stream_ports = match &args.stream_ports {
        Some(p) => fuseone_gw::stream::Ports::parse(p)
            .unwrap_or_else(|e| fail(&format!("--stream-ports: {e}"))),
        None => Default::default(),
    };
    let stream_tls = |flag: &str, v: &Option<String>| match v {
        Some(p) => {
            fuseone_gw::stream::Ports::parse(p).unwrap_or_else(|e| fail(&format!("{flag}: {e}")))
        }
        None => Default::default(),
    };
    let stream_modes = fuseone_gw::stream::Modes {
        ports: stream_ports.clone(),
        tls: stream_tls("--stream-tls-ports", &args.stream_tls_ports),
        passthrough: stream_tls("--stream-passthrough-ports", &args.stream_passthrough_ports),
        udp: stream_tls("--stream-udp-ports", &args.stream_udp_ports),
    };
    let stream_udp_ports = stream_modes.udp.clone();
    let terminates = !stream_modes.tls.is_empty();
    fuseone_gw::stream::set_modes(stream_modes);
    // Bound before anything else, so that a taken port stops the start.
    let stream_listeners: Vec<std::net::TcpListener> = args
        .stream_listen
        .iter()
        .map(|a| {
            std::net::TcpListener::bind(a.as_str())
                .unwrap_or_else(|e| fail(&format!("--stream-listen {a}: {e}")))
        })
        .collect();
    let stream_udp: Vec<std::net::UdpSocket> = args
        .stream_udp_listen
        .iter()
        .map(|a| {
            std::net::UdpSocket::bind(a.as_str())
                .unwrap_or_else(|e| fail(&format!("--stream-udp-listen {a}: {e}")))
        })
        .collect();
    if let Some(conf) = &args.proxy_cache {
        if let Err(e) = fuseone_gw::plugins::cache::configure(conf) {
            fail(&format!("--proxy-cache: {e}"));
        }
    }
    if let Some(db) = &args.geoip_database {
        fuseone_gw::geoip::watch(db.clone(), std::time::Duration::from_secs(60))
            .unwrap_or_else(|e| fail(&format!("--geoip-database: {e}")));
    }
    if let Some(rules) = &args.waf_rules {
        use fuseone_gw::waf;
        let options = waf::Options {
            rules: rules.clone(),
            error_log: args.waf_error_log.clone(),
        };
        // checked now, with a default profile, rather than on first use
        let set =
            waf::RuleSet::new(&options).unwrap_or_else(|e| fail(&format!("--waf-rules: {e}")));
        match waf::Waf::load(&set, &Default::default()) {
            Ok(w) => log::info!("waf: {} rules", w.rule_count()),
            Err(e) => fail(&format!("--waf-rules: {e}")),
        }
        waf::install(set);
    }
    let store = match provider::start(
        source,
        args.tls_cert_dir.clone(),
        args.skip_plugins.clone(),
        Duration::from_millis(args.reload_interval_ms),
    ) {
        Ok(s) => s,
        Err(e) => {
            eprintln!("failed to load configuration: {e}");
            std::process::exit(1);
        }
    };

    if !args.trusted_addresses.is_empty() {
        match fuseone_gw::ipmatch::IpMatcher::new(&args.trusted_addresses) {
            Ok(m) => {
                let _ = fuseone_gw::plugins::redirect::TRUSTED_ADDRESSES.set(m.clone());
                if let Some(header) = &args.real_ip_header {
                    match fuseone_gw::realip::RealIp::new(header, m) {
                        Ok(r) => {
                            log::info!(
                                "client address: {} from {}",
                                r.header(),
                                args.trusted_addresses.join(", ")
                            );
                            let _ = fuseone_gw::realip::REAL_IP.set(r);
                        }
                        Err(e) => fail(&format!("--real-ip-header: {e}")),
                    }
                }
            }
            Err(e) => fail(&format!("--trusted-addresses: {e}")),
        }
    }

    if let Some(url) = &args.log_store {
        use fuseone_gw::logstore::{layout, sink};
        if !layout::valid_environment(&args.log_store_environment) {
            fail(&format!(
                "--log-store-environment {:?}: 1 to 64 letters, digits, - or _",
                args.log_store_environment
            ));
        }
        let mut c = sink::Config::new(url);
        c.token = args.log_store_token.clone();
        c.environment = args.log_store_environment.clone();
        c.batch_interval = Duration::from_millis(args.log_store_batch_ms.max(10));
        c.max_pending_bytes = args.log_store_max_pending_mb.max(1) << 20;
        sink::start(c).unwrap_or_else(|e| fail(&format!("--log-store: {e}")));
        log::info!("log store: access logs to {url}");
    }

    let pid = std::process::id();
    let conf = ServerConf {
        threads: args
            .threads
            .unwrap_or_else(|| std::thread::available_parallelism().map_or(1, |n| n.get())),
        work_stealing: args.work_stealing,
        pid_file: format!("/tmp/fuseone-gw-{pid}.pid"),
        upgrade_sock: format!("/tmp/fuseone-gw-{pid}-upgrade.sock"),
        grace_period_seconds: Some(args.shutdown_grace_secs),
        ..Default::default()
    };
    let mut server = Server::new_with_opt_and_conf(None, conf);
    server.bootstrap();

    let dns = Arc::new(DnsCache::new(Duration::from_secs(args.dns_ttl_secs)));
    let mut app = pingora::proxy::http_proxy(
        &server.configuration,
        Gateway {
            store: store.clone(),
            dns: dns.clone(),
            keepalive_secs: args.keepalive_timeout_secs,
            upstream_timeout: Duration::from_secs(args.upstream_timeout_secs),
        },
    );
    let mut options = HttpServerOptions::default();
    // Pingora counts the reuses left after the first request: a connection
    // serving N requests is reused N - 1 times (0 serves one, as nginx).
    options.keepalive_request_limit = Some(args.keepalive_requests.saturating_sub(1));
    options.h2_idle_timeout = Some(Duration::from_secs(args.keepalive_timeout_secs));
    options.h2c = args.http2;
    app.server_options = Some(options);
    let mut proxy = Service::new(
        "fuseone-gw".to_string(),
        WithHeaderDeadline {
            app: Arc::new(app),
            timeout: Duration::from_secs(args.client_header_timeout_secs),
        },
    );
    proxy.add_tcp(&args.listen);
    if let Some(addr) = &args.listen_tls {
        if let Some(port) = addr.rsplit(':').next().and_then(|p| p.parse().ok()) {
            let _ = fuseone_gw::plugins::redirect::HTTPS_PORT.set(port);
        }
        let resolver = CertResolver {
            store: store.clone(),
            fallback_sni: args.tls_fallback_sni.as_deref().map(normalize_sni),
        };
        let mut tls = TlsSettings::with_callbacks(Box::new(resolver))
            .unwrap_or_else(|e| fail(&format!("TLS settings: {e}")));
        if let Err(e) = tls.set_groups_list(&args.tls_groups) {
            fail(&format!("--tls-groups {}: {e}", args.tls_groups));
        }
        tls.enable_h2();
        proxy.add_tls_with_settings(addr, None, tls);
    }
    server.add_service(proxy);

    if !stream_ports.is_empty()
        || !stream_listeners.is_empty()
        || !stream_udp_ports.is_empty()
        || !stream_udp.is_empty()
    {
        let mut stream = pingora::services::background::background_service(
            "stream",
            fuseone_gw::stream::Listeners {
                store: store.clone(),
                dns,
                bind: args.stream_bind,
                ports: stream_ports,
                udp_ports: stream_udp_ports,
                fixed: std::sync::Mutex::new(stream_listeners),
                fixed_udp: std::sync::Mutex::new(stream_udp),
                fallback_sni: args.tls_fallback_sni.as_deref().map(normalize_sni),
                acceptor: terminates.then(|| {
                    let fallback = args.tls_fallback_sni.as_deref().map(normalize_sni);
                    Arc::new(
                        fuseone_gw::stream::acceptor(store.clone(), &args.tls_groups, fallback)
                            .unwrap_or_else(|e| fail(&format!("stream TLS: {e}"))),
                    )
                }),
            },
        );
        stream.threads = Some(server.configuration.threads);
        server.add_service(stream);
    }

    fuseone_gw::metrics::CONSUMER_LABEL.store(
        args.metrics_consumer_label,
        std::sync::atomic::Ordering::Relaxed,
    );
    let mut prom = pingora_prometheus::prometheus_http_service();
    prom.add_tcp(&args.metrics_listen);
    server.add_service(prom);

    // As run_forever, with the log store's queue emptied once the runtimes
    // are gone: no request is left to log by then.
    server.run(pingora::server::RunArgs::default());
    if args.log_store.is_some() {
        fuseone_gw::logstore::sink::stop(Duration::from_secs(10));
    }
    std::process::exit(0)
}
