#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0
# What the log store costs the data plane: the same load with no log store
# (off), with one (on), and with one that cannot be reached (down). The modes
# are interleaved each round, and the median of the rounds is reported.
# Usage: ./overhead.sh [duration] [concurrency] [rounds]
set -uo pipefail
. "$(dirname "$0")/lib.sh"
DUR=${1:-15s}; CONC=${2:-64}; ROUNDS=${3:-5}
trap cleanup EXIT
cleanup; s3_up; logs_up lsb-logs
OUT=$(mktemp)
for r in $(seq "$ROUNDS"); do
  for mode in off on down; do
    case $mode in
      off)  gw_up lsb-gw ;;
      on)   gw_up lsb-gw --log-store http://lsb-logs:9095 --log-store-token in-tok --log-store-environment bench ;;
      down) gw_up lsb-gw --log-store http://lsb-nowhere:9095 --log-store-token in-tok --log-store-environment bench ;;
    esac
    "${OHA[@]}" --no-tui -z 3s -c "$CONC" http://lsb-gw:9080/bench >/dev/null 2>&1
    read -r rps p50 p99 ok n < <(oha_sum -z "$DUR" -c "$CONC" http://lsb-gw:9080/bench)
    sleep 2
    acc=$(metric lsb-gw 'fuseone_gw_logstore_records_total{result="accepted"}')
    drop=$(metric lsb-gw 'fuseone_gw_logstore_records_total{result="dropped"}')
    echo "$mode $r $rps $p50 $p99 $ok $n $acc $drop" | tee -a "$OUT"
    docker rm -f lsb-gw >/dev/null
  done
done
echo
echo "median of $ROUNDS rounds ($DUR, $CONC connections):"
python3 -I - "$OUT" <<'PY'
import sys, statistics as st
rows = [l.split() for l in open(sys.argv[1])]
base = None
print(f'{"mode":<6} {"rps":>8} {"p50_ms":>8} {"p99_ms":>8} {"vs off":>8}')
for mode in ["off", "on", "down"]:
    m = [r for r in rows if r[0] == mode]
    rps = st.median(float(r[2]) for r in m); p50 = st.median(float(r[3]) for r in m); p99 = st.median(float(r[4]) for r in m)
    base = base or rps
    print(f'{mode:<6} {rps:8.0f} {p50:8.3f} {p99:8.3f} {100*(rps/base-1):+7.1f}%')
PY
echo "log store: ingested=$(metric lsb-logs 'fuseone_gw_logstore_ingested_records_total{result="accepted"}') uploads=$(metric lsb-logs 'fuseone_gw_logstore_uploads_total{result="ok"}') bytes=$(metric lsb-logs fuseone_gw_logstore_upload_bytes_total)"
rm -f "$OUT"
