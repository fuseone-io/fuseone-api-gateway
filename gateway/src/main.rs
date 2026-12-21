use clap::Parser;
use fuseone_gw::dns::DnsCache;
use fuseone_gw::provider::{self, Source};
use fuseone_gw::proxy::Gateway;
use fuseone_gw::tls::{normalize_sni, CertResolver};
use pingora::listeners::tls::TlsSettings;
use pingora::server::configuration::ServerConf;
use pingora::server::Server;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

/// FuseOne API Gateway data plane (proof of concept on Pingora).
#[derive(Parser, Debug)]
#[command(version)]
struct Args {
    /// JSON snapshot with routes, services, upstreams and consumers.
    #[arg(long, env = "FUSEONE_GW_CONFIG", conflicts_with = "admin_url")]
    config: Option<PathBuf>,

    /// APISIX Admin API to read the configuration from, e.g. http://apisix:9180.
    #[arg(long, env = "FUSEONE_GW_ADMIN_URL", requires = "admin_key")]
    admin_url: Option<String>,

    /// APISIX Admin API key.
    #[arg(long, env = "FUSEONE_GW_ADMIN_KEY")]
    admin_key: Option<String>,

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

    /// How often to check the configuration source for changes.
    #[arg(long, env = "FUSEONE_GW_RELOAD_INTERVAL_MS", default_value_t = 1000)]
    reload_interval_ms: u64,

    /// How long resolved upstream names are cached, in seconds.
    #[arg(long, env = "FUSEONE_GW_DNS_TTL_SECS", default_value_t = 10)]
    dns_ttl_secs: u64,

    /// Let idle worker threads steal tasks from busy ones (tokio work-stealing).
    /// Off by default: each thread runs its own runtime, like nginx workers,
    /// which measured 20-40% faster in bench/.
    #[arg(long, env = "FUSEONE_GW_WORK_STEALING", default_value_t = false, action = clap::ArgAction::Set)]
    work_stealing: bool,

    /// Proxies (addresses or CIDRs, comma-separated) whose X-Forwarded-Proto
    /// is believed, e.g. a TLS-terminating load balancer. As APISIX's
    /// `apisix.trusted_addresses`; by default no client is trusted.
    #[arg(long, env = "FUSEONE_GW_TRUSTED_ADDRESSES", value_delimiter = ',')]
    trusted_addresses: Vec<String>,

    /// Plugins (comma-separated) to drop from the configuration before it is
    /// compiled, wherever they appear. For a shadow gateway that reads the
    /// same config as the primary, e.g. `proxy-mirror`, so it does not mirror
    /// traffic to itself.
    #[arg(long, env = "FUSEONE_GW_SKIP_PLUGINS", value_delimiter = ',')]
    skip_plugins: Vec<String>,

    /// Worker threads (default: number of CPUs).
    #[arg(long, env = "FUSEONE_GW_THREADS")]
    threads: Option<usize>,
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

    let source = match (&args.config, &args.admin_url, &args.admin_key) {
        (Some(path), _, _) => Source::File(path.clone()),
        (None, Some(url), Some(key)) => Source::AdminApi {
            url: url.clone(),
            key: key.clone(),
        },
        _ => {
            eprintln!("either --config or --admin-url with --admin-key is required");
            std::process::exit(2);
        }
    };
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
                let _ = fuseone_gw::plugins::redirect::TRUSTED_ADDRESSES.set(m);
            }
            Err(e) => fail(&format!("--trusted-addresses: {e}")),
        }
    }

    let pid = std::process::id();
    let conf = ServerConf {
        threads: args
            .threads
            .unwrap_or_else(|| std::thread::available_parallelism().map_or(1, |n| n.get())),
        work_stealing: args.work_stealing,
        pid_file: format!("/tmp/fuseone-gw-{pid}.pid"),
        upgrade_sock: format!("/tmp/fuseone-gw-{pid}-upgrade.sock"),
        ..Default::default()
    };
    let mut server = Server::new_with_opt_and_conf(None, conf);
    server.bootstrap();

    let mut proxy = pingora::proxy::http_proxy_service(
        &server.configuration,
        Gateway {
            store: store.clone(),
            dns: Arc::new(DnsCache::new(Duration::from_secs(args.dns_ttl_secs))),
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

    let mut prom = pingora_prometheus::prometheus_http_service();
    prom.add_tcp(&args.metrics_listen);
    server.add_service(prom);

    server.run_forever();
}
