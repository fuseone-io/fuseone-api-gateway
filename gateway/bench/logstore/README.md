# Log store bench

Measures the log store end to end: data planes → `fuseone-gw logs serve` → bucket.
[RustFS](https://github.com/rustfs/rustfs) is the S3 bucket. Everything runs in the
compose network of `../compose.yml`, which provides the `upstream` nginx; the bench
gateways of that compose (apisix, fuseone-gw) should be stopped while it runs.

| Service     | CPUs (one physical core = 2 SMT siblings) |
|-------------|-------------------------------------------|
| log store   | 0,6                                       |
| fuseone-gw  | 1,7 (`--threads 2`)                       |
| upstream    | 2,8                                       |
| RustFS      | 4,10                                      |
| load (oha)  | 3,5,9,11                                  |

Override with `LOGS_CPUS`, `GW_CPUS`, `S3_CPUS`, `CLIENT_CPUS`. The binary is
`target/release/fuseone-gw` from the `fogw-target` volume (see `../README.md`); the
containers run read-only, as uid 65532, like the image.

```bash
docker compose -f ../compose.yml up -d upstream
./overhead.sh 15s 64 5   # what the log store costs a data plane: off / on / log store down
./ingest.sh 20s 2 4 8    # records a second one log store pod takes
./query.sh 10000000      # query times over a day of 10M records, before and after compaction
./failures.sh 5000       # bucket down, log store killed, two replicas: nothing lost?
```

## Results (2026-12-23, Ryzen 5 3600X, one physical core per service)

### What it costs a data plane

`overhead.sh 15s 64 5`, median of 5 interleaved rounds, one gateway core saturated:

| mode                          |    rps | p50 ms | p99 ms | vs off |
|-------------------------------|-------:|-------:|-------:|-------:|
| no log store                  | 34 180 |  1.827 |  3.797 |        |
| log store on                  | 30 239 |  2.075 |  4.132 | -11.5% |
| log store unreachable         | 30 925 |  2.025 |  4.437 |  -9.5% |

About 3.8 µs of CPU per request: building the record (strings, ULID, trace ids), the
queue between threads, JSON and gzip. JSON and gzip alone are about 1 µs per record; no
single part dominates (zstd instead of gzip would save 0.1 µs). Below saturation it
shows as CPU, not as latency. With the log store unreachable nothing is sent; records
are built and dropped once the 64 MB buffer is full.

### Ingest: one log store pod

`ingest.sh 20s 2 4 8`: batches of 5000 records (567 KB gzipped) posted to `/v1/ingest`.

| concurrent batches | records/s | p99 per batch | RSS     |
|-------------------:|----------:|--------------:|--------:|
| 2                  |    90 000 |        334 ms | 180 MiB |
| 4                  |   100 000 |        431 ms | 259 MiB |
| 8                  |   130 000 |        609 ms | 586 MiB |

One log store core takes what three or four saturated gateway cores produce. The records
were all in the bucket 3 to 8 s after the load ended (flush every 10 s).

### Queries over a day

`query.sh 10000000`: 10 million records spread over one day (544 MB of Parquet), one
log store pod reading RustFS. Median of 3 runs.

| query (whole day)                      | before compaction | after |
|----------------------------------------|------------------:|------:|
| newest 100                             |            748 ms | 519 ms |
| one trace id                           |            173 ms | 186 ms |
| route + 5xx, 100                       |            370 ms | 386 ms |
| one consumer, 100                      |            371 ms | 383 ms |
| status 5xx, 100                        |            378 ms | 385 ms |
| latency ≥ 60 ms, 100                   |            373 ms | 382 ms |
| rare text (`/payments/12345`)          |         10 280 ms | 10 473 ms |

- A trace id is found through the bloom filters: 215 of 216 row groups skipped.
- Filters that match many records stop after the newest hour that fills the page; that
  hour is read whole (about 420 000 rows here).
- Text that matches few records reads the whole range: about 1 million rows a second on
  one core. Narrow the range, or add a field filter.
- The data was ingested fast, so there were only 94 files before compaction; with
  real traffic an hour has up to 60 files per pod, and compaction matters more.
  Compacting the day took 83 s on one core.

### Failures

`failures.sh 5000`: 5000 requests a second, then the bucket counted with DuckDB.

| case                                         | requests | in the bucket | duplicated rows | dropped |
|----------------------------------------------|---------:|--------------:|----------------:|--------:|
| bucket down 90 s (of 150 s)                  |  749 998 |       749 998 |               0 |       0 |
| log store SIGKILLed 3 times, back after 5 s  |  749 995 |       749 995 |               0 |       0 |
| 2 replicas, 2 data planes, 60 s              |  599 992 |       599 993 |               0 |       0 |

While the bucket was down, 355 000 records waited in the log store's write-ahead log
and the data planes kept getting answers. Each replica reads the records the other one
took. The one record more than the requests counted is a request in flight when oha
stopped.

The first run of this bench, before uploads moved to a thread of their own, found 25 000
duplicated rows in the bucket-down case: a slow upload held back the answers, the data
planes timed out and sent their batches again. Queries dropped the copies, but they
filled the write-ahead log faster.
