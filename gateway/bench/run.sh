#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# Load test both gateways with oha. Usage: ./run.sh [duration] [concurrency]
set -euo pipefail
DUR=${1:-20s}; CONC=${2:-64}
# Load is generated inside the compose network: host port mappings go through
# docker-proxy, which would dominate the measurement.
OHA="docker run --rm --network fogw-bench_default --cpuset-cpus ${CLIENT_CPUS:-3-5,9-11} ghcr.io/hatoo/oha:latest"
printf '%-8s %-12s %10s %9s %9s %9s %8s\n' scenario gateway rps p50_ms p99_ms p999_ms ok%
for sc in plain auth full; do
  path=/bench/$sc; [[ $sc == full ]] && path=/bench/full/x
  for gw in apisix:9080 fuseone-gw:9080; do
    name=${gw%%:*}; port=${gw##*:}
    $OHA -z 3s -c "$CONC" --no-tui -H 'apikey: bench-key' "http://$name:$port$path" >/dev/null 2>&1 || true
    json=$($OHA -z "$DUR" -c "$CONC" --no-tui --output-format json -H 'apikey: bench-key' "http://$name:$port$path")
    OHA_JSON=$json python3 - "$sc" "$name" <<'PY'
import json,os,sys
d=json.loads(os.environ["OHA_JSON"]); s=d["summary"]; p=d["latencyPercentiles"]
codes=d.get("statusCodeDistribution",{}); tot=sum(codes.values()) or 1
print(f'{sys.argv[1]:<8} {sys.argv[2]:<12} {s["requestsPerSec"]:10.0f} {p["p50"]*1000:9.3f} {p["p99"]*1000:9.3f} {p["p99.9"]*1000:9.3f} {100*codes.get("200",0)/tot:7.2f}')
PY
  done
done
echo
docker stats --no-stream --format 'table {{.Name}}\t{{.MemUsage}}\t{{.CPUPerc}}' fogw-bench-apisix-1 fogw-bench-fuseone-gw-1
