use clap::Parser;
use fuseone_gw::dns::DnsCache;
use fuseone_gw::provider::{self, Source};
use fuseone_gw::proxy::Gateway;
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
    let store = match provider::start(source, Duration::from_millis(args.reload_interval_ms)) {
        Ok(s) => s,
        Err(e) => {
            eprintln!("failed to load configuration: {e}");
            std::process::exit(1);
        }
    };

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
            store,
            dns: Arc::new(DnsCache::new(Duration::from_secs(args.dns_ttl_secs))),
        },
    );
    proxy.add_tcp(&args.listen);
    server.add_service(proxy);

    let mut prom = pingora_prometheus::prometheus_http_service();
    prom.add_tcp(&args.metrics_listen);
    server.add_service(prom);

    server.run_forever();
}
