#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# Create the benchmark routes in APISIX (fuseone-gw picks them up from the Admin API).
set -euo pipefail
ADMIN=${ADMIN:-http://127.0.0.1:19180}
KEY=${KEY:-bench-admin-key-0123456789abcdef}
put() { curl -fsS -o /dev/null -X PUT "$ADMIN/apisix/admin/$1" -H "X-API-KEY: $KEY" -H 'Content-Type: application/json' -d "$2"; }

# Same certificate for both gateways: APISIX gets it through the Admin API,
# fuseone-gw from ./certs (the Admin API never returns private keys).
# Generated in a container: ./certs may already exist as root (compose creates
# bind-mount sources), and the gateway runs as uid 65532.
if [ ! -f certs/bench.crt ]; then
  docker run --rm -v "$PWD/certs:/c" fuseone-gw-build-env sh -c '
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 365 \
      -keyout /c/bench.key -out /c/bench.crt -subj "/CN=bench.test" \
      -addext "subjectAltName=DNS:bench.test" 2>/dev/null && chmod 644 /c/bench.*'
fi

for i in $(seq 1 60); do curl -fsS -o /dev/null "$ADMIN/apisix/admin/routes" -H "X-API-KEY: $KEY" && break; sleep 1; done

put upstreams/bench '{"type":"roundrobin","scheme":"http","nodes":{"upstream:80":1},"pass_host":"pass"}'
put consumers '{"username":"bench","plugins":{"key-auth":{"key":"bench-key"}}}'
put routes/plain '{"uri":"/bench/plain","upstream_id":"bench"}'
put routes/auth  '{"uri":"/bench/auth","upstream_id":"bench","plugins":{"key-auth":{}}}'
put routes/full  '{"uri":"/bench/full/*","upstream_id":"bench","plugins":{
  "key-auth":{},
  "limit-count":{"count":100000000,"time_window":60,"key_type":"var","key":"remote_addr","rejected_code":429,"policy":"local"},
  "proxy-rewrite":{"regex_uri":["^/bench/full/(.*)","/$1"],"headers":{"set":{"x-env":"bench"}}}}}'
python3 - "$ADMIN" "$KEY" <<'PY'
import json, sys, urllib.request
admin, key = sys.argv[1:]
body = {"cert": open("certs/bench.crt").read(), "key": open("certs/bench.key").read(), "snis": ["bench.test"]}
req = urllib.request.Request(f"{admin}/apisix/admin/ssls/bench", method="PUT", data=json.dumps(body).encode(),
                             headers={"X-API-KEY": key, "Content-Type": "application/json"})
urllib.request.urlopen(req)
PY
echo "routes created"
