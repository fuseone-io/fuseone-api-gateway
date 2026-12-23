# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# Shared pieces of the log store bench. Source it.
# Layout on a 6-core/12-thread host (CPU n and n+6 share a core):
#   log store 0,6 | fuseone-gw 1,7 | upstream 2,8 (compose) | RustFS 4,10 | oha 3,5,9,11
NET=${NET:-fogw-bench_default}
IMG=${IMG:-fuseone-gw-build-env}           # has the release binary's glibc
BINVOL=${BINVOL:-fogw-target}              # cargo target volume, release/fuseone-gw
HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
LOGS_CPUS=${LOGS_CPUS:-0,6}; GW_CPUS=${GW_CPUS:-1,7}; S3_CPUS=${S3_CPUS:-4,10}; CLIENT_CPUS=${CLIENT_CPUS:-3,5,9,11}
S3ENV=(-e AWS_ACCESS_KEY_ID=bench -e AWS_SECRET_ACCESS_KEY=bench-secret-key -e AWS_REGION=us-east-1
       -e AWS_ENDPOINT=http://lsb-s3:9000 -e AWS_ALLOW_HTTP=true)
OHA=(docker run --rm --network "$NET" --cpuset-cpus "$CLIENT_CPUS" -v "$HERE/.work:/w:ro" ghcr.io/hatoo/oha:latest)

s3_up() {
  docker volume create lsb-s3 >/dev/null
  docker run -d --name lsb-s3 --network "$NET" --cpuset-cpus "$S3_CPUS" -v lsb-s3:/data \
    -e RUSTFS_ACCESS_KEY=bench -e RUSTFS_SECRET_KEY=bench-secret-key rustfs/rustfs >/dev/null
  for _ in $(seq 60); do
    docker run --rm --network "$NET" "${S3ENV[@]}" amazon/aws-cli --endpoint-url http://lsb-s3:9000 \
      s3 mb s3://logs >/dev/null 2>&1 && return 0
    docker run --rm --network "$NET" "${S3ENV[@]}" amazon/aws-cli --endpoint-url http://lsb-s3:9000 \
      s3 ls s3://logs >/dev/null 2>&1 && return 0
    sleep 1
  done
  echo "RustFS did not start" >&2; return 1
}

# logs_up NAME [flags...]: a log store taking batches, WAL on its own volume.
logs_up() {
  local name=$1; shift
  docker volume create "$name-wal" >/dev/null
  docker run -d --name "$name" --network "$NET" --cpuset-cpus "$LOGS_CPUS" --read-only --tmpfs /tmp \
    -v "$BINVOL:/t:ro" -v "$name-wal:/data" "${S3ENV[@]}" -e RUST_LOG=warn "$IMG" \
    /t/release/fuseone-gw logs serve --store s3://logs/gw --wal-dir /data/wal \
    --ingest-token in-tok --token q-tok --environment bench --instance "$name" \
    --listen 0.0.0.0:9095 --metrics-listen 0.0.0.0:9091 "$@" >/dev/null
  wait_http "http://$name:9095/healthz"
}

# gw_up NAME [flags...]: a data plane proxying /bench to the compose upstream.
gw_up() {
  local name=$1; shift
  mkdir -p "$HERE/.work"
  echo '{"routes":[{"id":"bench","uri":"/bench","upstream":{"nodes":{"upstream:80":1}}}]}' > "$HERE/.work/config.json"
  docker run -d --name "$name" --network "$NET" --cpuset-cpus "$GW_CPUS" --read-only --tmpfs /tmp \
    -v "$BINVOL:/t:ro" -v "$HERE/.work/config.json:/c.json:ro" -e RUST_LOG=warn "$IMG" \
    /t/release/fuseone-gw --config /c.json --threads 2 --listen 0.0.0.0:9080 \
    --metrics-listen 0.0.0.0:9091 "$@" >/dev/null
  wait_http "http://$name:9080/bench"
}

wait_http() {
  for _ in $(seq 100); do
    docker run --rm --network "$NET" curlimages/curl -s -o /dev/null -m 1 "$1" && return 0
    sleep 0.3
  done
  echo "$1 did not answer" >&2; return 1
}

# metric HOST NAME: a Prometheus sample's value (0 if absent).
metric() {
  docker run --rm --network "$NET" curlimages/curl -s "http://$1:9091/metrics" |
    awk -v m="$2" '$1==m {print $2; f=1} END {if (!f) print 0}'
}

# oha_sum ARGS...: "rps p50_ms p99_ms ok% requests" of an oha run.
oha_sum() {
  "${OHA[@]}" --no-tui --output-format json "$@" | python3 -I "$HERE/summary.py"
}

cleanup() {
  docker rm -f lsb-gw lsb-gw2 lsb-logs lsb-logs2 lsb-s3 >/dev/null 2>&1
  docker volume rm lsb-s3 lsb-logs-wal lsb-logs2-wal >/dev/null 2>&1
  true
}

# duck SQL: runs SQL in DuckDB with the bucket as secret.
duck() {
  docker run --rm --network "$NET" duckdb/duckdb duckdb -csv -c "INSTALL httpfs; LOAD httpfs;
    CREATE SECRET (TYPE s3, KEY_ID 'bench', SECRET 'bench-secret-key', REGION 'us-east-1',
      ENDPOINT 'lsb-s3:9000', URL_STYLE 'path', USE_SSL false); $1" | tail -n 2
}
