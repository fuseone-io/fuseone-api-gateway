#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0
# Query times over a day of logs, before and after compaction.
# Usage: ./query.sh [records] [day YYYY-MM-DD, default yesterday UTC]
set -uo pipefail
. "$(dirname "$0")/lib.sh"
N=${1:-10000000}; DAY=${2:-$(date -u -d yesterday +%F)}
NEXT=$(date -u -d "$DAY + 1 day" +%F)
trap cleanup EXIT
cleanup; s3_up
logs_up lsb-logs --no-compact --flush-secs 30
docker rm -f lsb-gen >/dev/null 2>&1
docker run -d --name lsb-gen --network "$NET" --cpuset-cpus "$CLIENT_CPUS" -v "$HERE:/b:ro" \
  python:3.13-alpine python3 -I /b/gen.py day http://lsb-logs:9095 in-tok bench "$DAY" "$N" >/dev/null
docker wait lsb-gen >/dev/null 2>&1 || true
GEN=$(docker logs lsb-gen 2>&1 | tail -1); docker rm lsb-gen >/dev/null
echo "ingest: $GEN"
while [[ $(metric lsb-logs fuseone_gw_logstore_pending_records) != 0 ]]; do sleep 2; done
TRACE=$(python3 -c "import json,sys;print(json.loads(sys.argv[1])['traces'][0])" "$GEN")

files() {
  docker run --rm --network "$NET" "${S3ENV[@]}" amazon/aws-cli --endpoint-url http://lsb-s3:9000 \
    s3 ls --recursive --summarize s3://logs/gw/logs/bench/ | awk '/\.parquet$/ {n++; b+=$3} END {printf "%d files, %.0f MB", n, b/1e6}'
}

# q NAME QUERY: median of 3 runs, in ms, and what the answer scanned.
q() {
  local times=() body
  for _ in 1 2 3; do
    body=$(docker run --rm --network "$NET" curlimages/curl -s -H 'Authorization: Bearer q-tok' \
      -w '\n%{time_total}' "http://lsb-logs:9095/v1/logs?environment=bench&from=$DAY&to=$NEXT&$2")
    times+=("$(tail -1 <<<"$body")")
  done
  python3 -I - "$1" "$(head -n -1 <<<"$body")" "${times[@]}" <<'PY'
import json, statistics, sys
name, body, *t = sys.argv[1:]
d = json.loads(body); s = d.get("scanned", {})
ms = statistics.median(float(x) for x in t) * 1000
print(f'{name:<34} {ms:9.0f} ms  {len(d.get("records", [])):4d} rec  '
      f'files {s.get("files")}  row groups {s.get("row_groups")} (skipped {s.get("row_groups_skipped")})  rows {s.get("rows")}')
PY
}

queries() {
  q "newest 100" "limit=100"
  q "one trace id" "trace_id=$TRACE"
  q "route + 5xx, 100" "route_id=route-7&status=5xx&limit=100"
  q "one consumer, 100" "consumer=consumer-42&limit=100"
  q "status 5xx, 100" "status=5xx&limit=100"
  q "slow (>= 60 ms), 100" "min_latency_ms=60&limit=100"
  q "text, rare (/payments/12345)" "q=/payments/12345&limit=100"
}

echo; echo "before compaction: $(files)"; queries
docker rm -f lsb-logs >/dev/null
t0=$(date +%s)
logs_up lsb-logs --compact-interval-secs 10 --compact-settle-mins 1 --compact-lookback-hours 72
while :; do
  sleep 10
  before=$(metric lsb-logs fuseone_gw_logstore_compacted_files_total)
  passes=$(metric lsb-logs 'fuseone_gw_logstore_compactions_total{result="ok"}')
  sleep 12
  after=$(metric lsb-logs fuseone_gw_logstore_compacted_files_total)
  [[ $after != 0 && $after == "$before" && ${passes%.*} -ge 2 ]] && break
done
echo; echo "compaction: $(metric lsb-logs fuseone_gw_logstore_compacted_files_total) files merged in ~$(( $(date +%s) - t0 - 22 ))s (one pod, one core)"
# The replaced files are kept 10 minutes for queries that started before.
echo "after compaction: $(files) in the bucket (replaced files still there for 10 min; queries skip them)"
queries
