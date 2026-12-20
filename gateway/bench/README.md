# fuseone-gw vs APISIX: side-by-side bench

Runs APISIX 3.21 and fuseone-gw on the same routes. fuseone-gw reads its configuration
from APISIX's Admin API, so a single setup drives both gateways.

| Service    | CPUs  | Notes                                     |
|------------|-------|-------------------------------------------|
| apisix     | 0,1   | `worker_processes: 2`, access log off     |
| fuseone-gw | 2,3   | `--threads 2`, mimalloc, no work-stealing, polls Admin API every 250ms |
| upstream   | 4-7   | nginx returning a fixed 200               |
| oha        | 8-11  | load generator, inside the compose network |

```bash
# binary (hosts without BuildKit; with BuildKit use GW_DOCKERFILE=../Dockerfile and context ..)
docker build --target build-env -t fuseone-gw-build-env ..
docker run --rm -v "$PWD/..:/src" -w /src fuseone-gw-build-env cargo build --release
mkdir -p .bin && cp ../target/release/fuseone-gw .bin/

docker compose up -d --build
./setup.sh          # routes, upstream, consumer
./conformance.py    # same request -> same status, error body and auth headers on both
./propagation.sh    # Admin API write -> route served
./run.sh 20s 64     # load: plain, key-auth, key-auth + limit-count + proxy-rewrite
./matrix.sh 2 20s 64  # allocator x work-stealing (needs .bin/fuseone-gw-{glibc,jemalloc,mimalloc})
docker compose down -v
```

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
covers 45 cases (see the gateway README for the current count).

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
