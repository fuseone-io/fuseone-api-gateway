#!/usr/bin/env bash
# Create the benchmark routes in APISIX (fuseone-gw picks them up from the Admin API).
set -euo pipefail
ADMIN=${ADMIN:-http://127.0.0.1:19180}
KEY=${KEY:-bench-admin-key-0123456789abcdef}
put() { curl -fsS -o /dev/null -X PUT "$ADMIN/apisix/admin/$1" -H "X-API-KEY: $KEY" -H 'Content-Type: application/json' -d "$2"; }

for i in $(seq 1 60); do curl -fsS -o /dev/null "$ADMIN/apisix/admin/routes" -H "X-API-KEY: $KEY" && break; sleep 1; done

put upstreams/bench '{"type":"roundrobin","scheme":"http","nodes":{"upstream:80":1},"pass_host":"pass"}'
put consumers '{"username":"bench","plugins":{"key-auth":{"key":"bench-key"}}}'
put routes/plain '{"uri":"/bench/plain","upstream_id":"bench"}'
put routes/auth  '{"uri":"/bench/auth","upstream_id":"bench","plugins":{"key-auth":{}}}'
put routes/full  '{"uri":"/bench/full/*","upstream_id":"bench","plugins":{
  "key-auth":{},
  "limit-count":{"count":100000000,"time_window":60,"key_type":"var","key":"remote_addr","rejected_code":429,"policy":"local"},
  "proxy-rewrite":{"regex_uri":["^/bench/full/(.*)","/$1"],"headers":{"set":{"x-env":"bench"}}}}}'
# conformance-only routes
put routes/limited '{"uri":"/conf/limited","upstream_id":"bench","plugins":{
  "limit-count":{"count":2,"time_window":60,"key_type":"var","key":"remote_addr","rejected_code":429,"policy":"local"}}}'
put routes/rewrite '{"uri":"/conf/old/*","upstream_id":"bench","plugins":{"proxy-rewrite":{"regex_uri":["^/conf/old/(.*)","/new/$1"]}}}'
echo "routes created"
