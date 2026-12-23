#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0
# Records under failures, at a steady rate: the bucket down for 90 s, the log
# store killed (SIGKILL) three times, and two log store replicas taking
# records side by side. Each case ends by counting the bucket with DuckDB.
# Usage: ./failures.sh [rate per second]
set -uo pipefail
. "$(dirname "$0")/lib.sh"
RATE=${1:-5000}
trap cleanup EXIT
GWFLAGS=(--log-store-token in-tok --log-store-environment bench)

load() { # load SECONDS HOST [GW]: steady load in the background; prints the container
  docker run -d --network "$NET" --cpuset-cpus "$CLIENT_CPUS" ghcr.io/hatoo/oha:latest --no-tui \
    -z "${1}s" -q "$RATE" -c 32 -H "host: $2" --output-format json "http://${3:-lsb-gw}:9080/bench"
}
sent() { # sent CONTAINER: 200s the load got
  docker wait "$1" >/dev/null
  docker logs "$1" 2>/dev/null | python3 -I -c 'import json,sys;print(json.load(sys.stdin)["statusCodeDistribution"].get("200",0))'
  docker rm "$1" >/dev/null
}
drain() { # drain HOST...: until nothing waits anywhere
  for h in "$@"; do
    while [[ $(metric "$h" fuseone_gw_logstore_pending_records) != 0 ]]; do sleep 1; done
  done
}
bucket() { # bucket [WHERE]: "rows distinct_ids" in the bucket
  duck "SELECT count(*), count(DISTINCT id) FROM read_parquet('s3://logs/gw/logs/bench/*/*/*/*/*.parquet') ${1:-};" | tail -1 | tr , ' '
}
report() { # report NAME SENT HOST...
  local name=$1 s=$2; shift 2
  local acc=0 drop=0
  for h in "$@"; do
    acc=$((acc + $(metric "$h" 'fuseone_gw_logstore_records_total{result="accepted"}' | cut -d. -f1)))
    drop=$((drop + $(metric "$h" 'fuseone_gw_logstore_records_total{result="dropped"}' | cut -d. -f1)))
  done
  read -r rows ids < <(bucket "WHERE host LIKE 'case-%'")
  echo "$name: requests $s, sent by the data planes $acc, dropped $drop, in the bucket $ids (rows $rows)"
}

echo "== the bucket down for 90 s, $RATE requests/s for 150 s"
cleanup; s3_up; logs_up lsb-logs --flush-secs 5
gw_up lsb-gw --log-store http://lsb-logs:9095 "${GWFLAGS[@]}"
L=$(load 150 case-bucket)
sleep 20; docker stop lsb-s3 >/dev/null; echo "  t=20s bucket stopped"
sleep 60; echo "  t=80s log store pending: $(metric lsb-logs fuseone_gw_logstore_pending_records), upload errors: $(metric lsb-logs 'fuseone_gw_logstore_uploads_total{result="error"}')"
sleep 30; docker start lsb-s3 >/dev/null; echo "  t=110s bucket back"
S=$(sent "$L"); sleep 3; drain lsb-gw lsb-logs
report "  result" "$S" lsb-gw

echo "== the log store killed 3 times, $RATE requests/s for 150 s"
cleanup; s3_up; logs_up lsb-logs --flush-secs 5
gw_up lsb-gw --log-store http://lsb-logs:9095 "${GWFLAGS[@]}"
L=$(load 150 case-kill)
for t in 30 70 110; do
  sleep $((t == 30 ? 30 : 40))
  docker kill -s KILL lsb-logs >/dev/null; docker rm lsb-logs >/dev/null
  echo "  t=${t}s killed; data plane waiting: $(metric lsb-gw fuseone_gw_logstore_pending_records)"
  sleep 5; logs_up lsb-logs --flush-secs 5; echo "  t=$((t + 5))s back"
done
S=$(sent "$L"); sleep 3; drain lsb-gw lsb-logs
report "  result" "$S" lsb-gw

echo "== two log store replicas, two data planes, $RATE requests/s each for 60 s"
cleanup; s3_up; logs_up lsb-logs --flush-secs 5; logs_up lsb-logs2 --flush-secs 5
gw_up lsb-gw --log-store http://lsb-logs:9095 "${GWFLAGS[@]}"
gw_up lsb-gw2 --log-store http://lsb-logs2:9095 "${GWFLAGS[@]}"
L1=$(load 60 case-a lsb-gw); L2=$(load 60 case-b lsb-gw2)
S=$(( $(sent "$L1") + $(sent "$L2") )); sleep 3; drain lsb-gw lsb-gw2 lsb-logs lsb-logs2
report "  result" "$S" lsb-gw lsb-gw2
for pair in "lsb-logs case-b" "lsb-logs2 case-a"; do
  set -- $pair
  n=$(docker run --rm --network "$NET" curlimages/curl -s -H 'Authorization: Bearer q-tok' \
    "http://$1:9095/v1/logs?environment=bench&host=$2&limit=5" | python3 -c 'import json,sys;print(len(json.load(sys.stdin)["records"]))')
  echo "  $1 reads records the other replica took ($2): $n of 5"
done
