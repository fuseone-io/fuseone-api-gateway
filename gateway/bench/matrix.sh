#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# Allocator x work-stealing matrix for fuseone-gw, with APISIX as a drift control.
# Needs .bin/fuseone-gw-{glibc,jemalloc,mimalloc}. Usage: ./matrix.sh [rounds] [duration] [conns]
set -euo pipefail
ROUNDS=${1:-2}; DUR=${2:-20s}; CONC=${3:-64}
OHA="docker run --rm --network fogw-bench_default --cpuset-cpus ${CLIENT_CPUS:-3-5,9-11} ghcr.io/hatoo/oha:latest"
measure() { # label url
  $OHA -z 3s -c "$CONC" --no-tui -H 'apikey: bench-key' "$2" >/dev/null 2>&1 || true
  OHA_JSON=$($OHA -z "$DUR" -c "$CONC" --no-tui --output-format json -H 'apikey: bench-key' "$2") \
  python3 - "$1" <<'PY'
import json,os,sys
d=json.loads(os.environ["OHA_JSON"]); s=d["summary"]; p=d["latencyPercentiles"]
c=d.get("statusCodeDistribution",{}); ok=100*c.get("200",0)/(sum(c.values()) or 1)
print(f'{sys.argv[1]:<34} {s["requestsPerSec"]:8.0f} {p["p50"]*1000:7.3f} {p["p99"]*1000:7.3f} {ok:6.2f}', flush=True)
PY
}
both() { measure "$1 plain" "http://$2:9080/bench/plain"; measure "$1 full" "http://$2:9080/bench/full/x"; }
printf '%-34s %8s %7s %7s %6s\n' config rps p50_ms p99_ms ok%
for r in $(seq 1 "$ROUNDS"); do
  echo "# round $r"
  both "apisix" apisix
  for alloc in glibc jemalloc mimalloc; do
    for ws in true false; do
      GW_BIN=fuseone-gw-$alloc GW_WORK_STEALING=$ws docker compose up -d fuseone-gw >/dev/null 2>&1
      for i in $(seq 1 50); do
        [[ $($OHA -n 1 -c 1 --no-tui --output-format json http://fuseone-gw:9080/bench/plain 2>/dev/null | grep -c '"200"') -ge 1 ]] && break; sleep 0.5
      done
      both "gw $alloc steal=$ws" fuseone-gw
    done
  done
  both "apisix" apisix
done
