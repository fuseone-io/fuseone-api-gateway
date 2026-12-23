#!/usr/bin/env python3
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0
"""Synthetic access log records for the log store bench.

  gen.py batch OUT N              one gzipped NDJSON batch of N records (now)
  gen.py day URL TOKEN ENV DAY N  N records spread over a UTC day (YYYY-MM-DD),
                                  posted to URL/v1/ingest in batches of 5000

Records look like a busy API: 40 routes, 200 consumers, 2% 5xx, 5% 4xx, a
trace id on 30% of them. Every record gets a unique ULID-like id.
"""
import gzip, json, os, random, sys, time, urllib.request
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone

ROUTES = [f"route-{i}" for i in range(40)]
CONSUMERS = [f"consumer-{i}" for i in range(200)]
PATHS = ["/orders", "/users", "/items", "/payments", "/search", "/carts"]
AGENTS = ["curl/8.5", "okhttp/4.12", "Mozilla/5.0", "python-requests/2.32", "Go-http-client/2.0"]

def record(rng, t_ns):
    ms = t_ns // 1_000_000
    rid = (ms << 80) | rng.getrandbits(80)
    r = rng.random()
    status = 503 if r < 0.02 else (404 if r < 0.07 else 200)
    route = rng.choice(ROUTES)
    trace = "%032x" % rng.getrandbits(128) if rng.random() < 0.3 else None
    path = rng.choice(PATHS)
    return {
        "time_ns": t_ns, "id": rid, "kind": "http", "route_id": route, "service_id": None,
        "consumer": rng.choice(CONSUMERS) if rng.random() < 0.8 else None,
        "method": rng.choice(["GET", "GET", "GET", "POST", "PUT"]), "host": "api.bench",
        "uri": f"{path}/{rng.randrange(100000)}?page={rng.randrange(10)}", "status": status,
        "client_ip": f"10.{rng.randrange(4)}.{rng.randrange(256)}.{rng.randrange(256)}",
        "protocol": "HTTP/1.1", "upstream_addr": "10.9.0.2:80",
        "upstream_status": status if status != 404 else None,
        "latency_ms": round(rng.expovariate(1 / 8), 3), "upstream_latency_ms": round(rng.expovariate(1 / 6), 3),
        "request_bytes": rng.randrange(200, 2000), "response_bytes": rng.randrange(200, 20000),
        "user_agent": rng.choice(AGENTS), "trace_id": trace,
        "span_id": "%016x" % rng.getrandbits(64) if trace else None,
    }

def body(records):
    return gzip.compress("".join(json.dumps(r, separators=(",", ":")) + "\n" for r in records).encode(), 1)

def main():
    rng = random.Random(int(os.environ.get("SEED", "7")))
    if sys.argv[1] == "batch":
        out, n = sys.argv[2], int(sys.argv[3])
        now = time.time_ns()
        recs = [record(rng, now + i * 1000) for i in range(n)]
        open(out, "wb").write(body(recs))
        return
    url, token, env, day, n = sys.argv[2:7]
    n = int(n)
    start = int(datetime.strptime(day, "%Y-%m-%d").replace(tzinfo=timezone.utc).timestamp()) * 10**9
    step = 86_400 * 10**9 // n
    size = 5000
    traces = []
    def post(k):
        r = random.Random(k)
        lo = k * size
        recs = [record(r, start + (lo + i) * step) for i in range(min(size, n - lo))]
        if k % 97 == 0:
            traces.extend(x["trace_id"] for x in recs[:3] if x["trace_id"])
        req = urllib.request.Request(
            f"{url}/v1/ingest?environment={env}", data=body(recs), method="POST",
            headers={"content-encoding": "gzip", "authorization": f"Bearer {token}"})
        for attempt in range(20):
            try:
                urllib.request.urlopen(req, timeout=60).read()
                return len(recs)
            except Exception as e:
                time.sleep(0.5 * (attempt + 1))
        raise SystemExit(f"batch {k} not taken")
    t0 = time.time()
    with ThreadPoolExecutor(8) as ex:
        sent = sum(ex.map(post, range((n + size - 1) // size)))
    dt = time.time() - t0
    print(json.dumps({"records": sent, "seconds": round(dt, 1), "traces": traces[:5]}))

main()
