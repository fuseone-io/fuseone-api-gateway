# fuseone-gw vs APISIX: side-by-side bench

The log store has a bench of its own: [logstore/](logstore/README.md).

Runs APISIX 3.21 and fuseone-gw on the same routes. fuseone-gw reads its configuration
from APISIX's Admin API, so a single setup drives both gateways.

| Service    | CPUs (one physical core = 2 SMT siblings) | Notes |
|------------|------------|-------------------------------------------|
| apisix     | 0,6        | `worker_processes: 2`, access log off     |
| fuseone-gw | 1,7        | `--threads 2`, mimalloc, no work-stealing, polls Admin API every 250ms |
| upstream   | 2,8        | nginx returning a fixed 200               |
| oha        | 3-5,9-11   | load generator, inside the compose network |

The defaults fit a 6-core/12-thread CPU where CPU n and n+6 share a core (`lscpu -e`).
Override with `APISIX_CPUS`, `GW_CPUS`, `UPSTREAM_CPUS` and `CLIENT_CPUS`, keeping SMT
siblings together.

```bash
# binary (hosts without BuildKit; with BuildKit use GW_DOCKERFILE=../Dockerfile and context ..)
docker build --target build-env -t fuseone-gw-build-env ..
docker run --rm -v "$PWD/..:/src" -w /src fuseone-gw-build-env cargo build --release
mkdir -p .bin && cp ../target/release/fuseone-gw .bin/

docker compose up -d --build
./setup.sh          # routes, upstream, consumer
./conformance.py    # same request -> same status, body and relevant headers on both;
                    # log entries are compared through the logsink service (.logs/)
                    # external auth runs against real servers: opa, ldap (OpenLDAP)
                    # and keycloak (realm in keycloak/; tokens asked on host port 18180);
                    # limit-count against redis, redis-cluster and redis-sentinel
./propagation.sh    # Admin API write -> route served
./run.sh 20s 64     # load: plain, key-auth, key-auth + limit-count + proxy-rewrite
./matrix.sh 2 20s 64  # allocator x work-stealing (needs .bin/fuseone-gw-{glibc,jemalloc,mimalloc})
./tls-bench.sh 15s 64 # HTTPS: new connection per request and keep-alive, PQ vs X25519
docker compose down -v
```

Route parameters (`/users/:id`) need APISIX's router `radixtree_uri_with_parameter`
and fuseone-gw's `--uri-params`; to run the conformance with both:

```bash
sed 's/^  node_listen: 9080$/&\n  router:\n    http: radixtree_uri_with_parameter/' apisix.yaml > .apisix-uri-params.yaml
APISIX_CONFIG=./.apisix-uri-params.yaml URI_PARAMS=true docker compose up -d apisix fuseone-gw
./conformance.py
```

## Fair CPU layout and TLS (2026-12-20)

Until this run the gateways were pinned to CPUs 0,1 and 2,3 and oha to 8-11. On this
host CPU n and n+6 are SMT siblings, so fuseone-gw shared its two physical cores with the
load generator while APISIX shared its cores with the lightly loaded upstream. That cost
fuseone-gw up to 40% on TLS handshakes, where crypto saturates the core. Each gateway now
gets one whole physical core; earlier sections below were measured with the old layout and
understate fuseone-gw.

`run.sh 15s 64`, one round:

| scenario | apisix rps | fuseone-gw rps | apisix p99 ms | fuseone-gw p99 ms |
|----------|-----------:|---------------:|--------------:|------------------:|
| plain    |     28 843 |         40 468 |          4.82 |              2.71 |
| auth     |     26 374 |         40 056 |          5.09 |              2.74 |
| full     |     18 719 |         36 067 |          6.48 |              2.94 |

fuseone-gw: +40% plain, +52% key-auth, +93% with key-auth + limit-count + proxy-rewrite.
Absolute numbers are lower than in earlier runs because each gateway now has one physical
core instead of two (shared) ones.

`tls-bench.sh 15s 64`: HTTPS with SNI `bench.test` (P-256 certificate), both gateways
negotiating X25519MLKEM768 with oha (rustls).

| scenario                         | rps    | p50 ms | p99 ms |
|----------------------------------|-------:|-------:|-------:|
| new conn/req, apisix (PQ)        |  3 608 |  17.96 |  34.57 |
| new conn/req, fuseone-gw (PQ)    |  3 307 |  19.35 |  32.86 |
| new conn/req, fuseone-gw (X25519)|  3 987 |  15.92 |  28.19 |
| keep-alive, apisix (PQ)          | 23 913 |   2.68 |   5.56 |
| keep-alive, fuseone-gw (PQ)      | 30 143 |   2.09 |   3.66 |

- Post-quantum costs fuseone-gw 17% of handshake throughput (3.3k vs 4.0k new
  connections/s on one core); with keep-alive it does not show.
- On handshakes fuseone-gw is 8% behind APISIX: CPU per new connection measured 414 µs
  vs 375 µs (cgroup `usage_usec` over 20 000 requests). Same handshake bytes on the wire;
  differences seen: OpenSSL default stateless tickets (233-byte tickets, APISIX uses a
  session cache with 57-byte tickets) and the HTTP response split into two TLS records.
- OpenSSL 4.1 (static, vendored by pingora-openssl) vs Debian's 3.5 shared library:
  no measurable difference on handshakes or keep-alive (A/B, 2 rounds each).
- Upstream pool contention shows in fuseone-gw logs under connection churn
  (`failed to acquire reusable stream`); it does not lose requests.

## Allocator and threading (2026-12-20)

`matrix.sh`, 64 connections, 20s, mean of 2 rounds. APISIX ran at the start and end of each
round as a drift control (plain 42.6k-45.8k, full 28.0k-28.5k across the 4 runs).

| config                        | plain rps | full rps | full p99 ms |
|-------------------------------|----------:|---------:|------------:|
| apisix                        |    44 384 |   28 259 |        5.67 |
| gw glibc, work-stealing       |    33 891 |   27 810 |        3.74 |
| gw glibc, no stealing         |    45 382 |   39 775 |        3.26 |
| gw jemalloc, work-stealing    |    42 481 |   38 126 |        3.39 |
| gw jemalloc, no stealing      |    45 923 |   44 666 |        3.15 |
| gw mimalloc, work-stealing    |    42 138 |   36 409 |        3.38 |
| **gw mimalloc, no stealing**  | **50 550**| **47 312**|   **2.45** |

Both changes help on their own and stack. mimalloc with one runtime per thread (the nginx
worker model) is now the default: +14% over APISIX on the bare proxy path, +67% with
key-auth + limit-count + proxy-rewrite, and less than half its p99. It was also the most
stable between rounds (50.9k / 50.2k).

Trade-off of no work-stealing: a connection stays on the thread that accepted it, so a few
very heavy long-lived connections can load threads unevenly, as with nginx workers.
`--work-stealing true` restores the tokio scheduler.

## First run (before the allocator and threading change)

Conformance: 12/12 checks identical (404, 401 missing/wrong key, 200 header/query key,
limit-count 200/200/429, regex rewrite, POST). Since wave 1 started, `conformance.py`
covers 468 cases (see the gateway README for the current count).

64 connections, 20s:

| scenario | gateway    |    rps | p50 ms | p99 ms | p99.9 ms |
|----------|------------|-------:|-------:|-------:|---------:|
| plain    | apisix     | 41 104 |   1.50 |   3.40 |     4.38 |
| plain    | fuseone-gw | 33 964 |   1.87 |   3.30 |     4.36 |
| auth     | apisix     | 36 886 |   1.64 |   3.95 |     5.29 |
| auth     | fuseone-gw | 33 379 |   1.91 |   3.20 |     4.17 |
| full     | apisix     | 25 567 |   2.42 |   5.47 |     7.16 |
| full     | fuseone-gw | 29 235 |   2.16 |   3.93 |     5.04 |

256 connections: plain 38.1k vs 32.9k, auth 35.6k vs 32.4k, full 24.0k vs 25.5k rps;
fuseone-gw p99 lower in every scenario.

Memory after load: APISIX 76 MiB, fuseone-gw 17 MiB.

Config propagation: APISIX ~10 ms (etcd watch), fuseone-gw 150-240 ms (250 ms polling).
The planned control-plane stream removes the polling delay.

Reading: plugins cost fuseone-gw little (-14% from plain to full vs -38% for APISIX),
and tail latency is lower. APISIX was ~17% ahead on the bare proxy path; the allocator
and threading change above closed that gap.

Found by this bench: upstream node names were resolved with blocking `getaddrinfo`
on every request (10.7k rps). Fixed with an async DNS cache (`src/dns.rs`).
