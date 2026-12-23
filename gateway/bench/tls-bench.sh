#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# TLS load test: new connection per request (handshake-bound) and keep-alive,
# APISIX vs fuseone-gw (post-quantum X25519MLKEM768 on both), plus fuseone-gw
# limited to classical X25519 to show what ML-KEM costs.
# Usage: ./tls-bench.sh [duration] [connections]
set -euo pipefail
DUR=${1:-15s}; CONC=${2:-64}
ip() { docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1"; }
oha() { # target-ip extra-args...
  local target=$1; shift
  docker run --rm --network fogw-bench_default --cpuset-cpus ${CLIENT_CPUS:-3-5,9-11} --add-host "bench.test:$target" \
    ghcr.io/hatoo/oha:latest --no-tui --insecure --output-format json "$@" \
    -H 'apikey: bench-key' https://bench.test:9443/bench/plain
}
measure() { # label target-ip extra-args...
  local label=$1 target=$2; shift 2
  oha "$target" -z 3s -c "$CONC" "$@" >/dev/null 2>&1 || true
  OHA_JSON=$(oha "$target" -z "$DUR" -c "$CONC" "$@") python3 - "$label" <<'PY'
import json, os, sys
d = json.loads(os.environ["OHA_JSON"]); s = d["summary"]; p = d["latencyPercentiles"]
c = d.get("statusCodeDistribution", {}); ok = 100 * c.get("200", 0) / (sum(c.values()) or 1)
print(f'{sys.argv[1]:<38} {s["requestsPerSec"]:9.0f} {p["p50"]*1000:8.2f} {p["p99"]*1000:8.2f} {ok:7.2f}', flush=True)
PY
}
restart_gw() {
  GW_TLS_GROUPS=$1 docker compose up -d fuseone-gw >/dev/null 2>&1
  for _ in $(seq 1 50); do
    docker run --rm --network fogw-bench_default fuseone-gw-build-env sh -c \
      'echo | openssl s_client -connect fuseone-gw:9443 -servername bench.test' >/dev/null 2>&1 && break
    sleep 0.3
  done
}
printf '%-38s %9s %8s %8s %7s\n' scenario rps p50_ms p99_ms ok%
restart_gw "X25519MLKEM768/X25519:P-256:P-384"
A=$(ip fogw-bench-apisix-1); G=$(ip fogw-bench-fuseone-gw-1)
measure "new conn/req  apisix (PQ)"         "$A" --disable-keepalive
measure "new conn/req  fuseone-gw (PQ)"     "$G" --disable-keepalive
measure "keep-alive    apisix (PQ)"         "$A"
measure "keep-alive    fuseone-gw (PQ)"     "$G"
restart_gw "X25519"
G=$(ip fogw-bench-fuseone-gw-1)
measure "new conn/req  fuseone-gw (X25519)" "$G" --disable-keepalive
restart_gw "X25519MLKEM768/X25519:P-256:P-384"
echo
docker run --rm --network fogw-bench_default fuseone-gw-build-env sh -c \
  'curl -s fuseone-gw:9091/metrics | grep "^fuseone_gw_tls_handshakes_total"' || true
