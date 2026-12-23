#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0
# How many records a second one log store pod (one physical core) takes:
# batches of 5000 gzipped records posted straight to /v1/ingest, then the
# time it needs to upload them to the bucket (RustFS).
# Usage: ./ingest.sh [duration] [concurrency...]
set -uo pipefail
. "$(dirname "$0")/lib.sh"
DUR=${1:-20s}; shift || true
CONCS=${*:-2 4 8}
trap cleanup EXIT
mkdir -p "$HERE/.work"
python3 -I "$HERE/gen.py" batch "$HERE/.work/batch.gz" 5000
echo "batch: 5000 records, $(stat -c %s "$HERE/.work/batch.gz") bytes gzipped"
printf '%-5s %9s %11s %9s %7s %10s %9s\n' conc batches/s records/s p99_ms ok% upload_s rss
for c in $CONCS; do
  cleanup; s3_up; logs_up lsb-logs --flush-secs 10
  read -r rps p50 p99 ok n < <(oha_sum -z "$DUR" -c "$c" -m POST -D /w/batch.gz \
    -H 'content-encoding: gzip' -H 'authorization: Bearer in-tok' \
    'http://lsb-logs:9095/v1/ingest?environment=bench')
  rss=$(docker stats --no-stream --format '{{.MemUsage}}' lsb-logs | cut -d/ -f1)
  t0=$(date +%s.%N)
  while [[ $(metric lsb-logs fuseone_gw_logstore_pending_records) != 0 ]]; do sleep 1; done
  up=$(python3 -c "import time;print(f'{time.time()-$t0:.0f}')")
  printf '%-5s %9.0f %11.0f %9s %7s %10s %9s\n' "$c" "$rps" "$(python3 -c "print($rps*5000)")" "$p99" "$ok" "$up" "$rss"
done
echo "upload_s: seconds after the load until every record was in the bucket (flush every 10 s)"
