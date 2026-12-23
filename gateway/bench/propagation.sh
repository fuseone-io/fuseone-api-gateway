#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# Time from Admin API write until each gateway serves the new route.
set -euo pipefail
ADMIN=${ADMIN:-http://127.0.0.1:19180}
KEY=${KEY:-bench-admin-key-0123456789abcdef}
for n in 1 2 3 4 5; do
  id=prop$RANDOM
  start=$(date +%s%N)
  curl -fsS -o /dev/null -X PUT "$ADMIN/apisix/admin/routes/$id" -H "X-API-KEY: $KEY" \
    -d "{\"uri\":\"/$id\",\"upstream_id\":\"bench\"}"
  a=; g=
  while [[ -z $a || -z $g ]]; do
    now=$(( ($(date +%s%N) - start) / 1000000 ))
    [[ -z $a && $(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:19080/$id) == 200 ]] && a=$now
    [[ -z $g && $(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:29080/$id) == 200 ]] && g=$now
    (( now > 10000 )) && break
  done
  echo "run $n: apisix=${a:-timeout}ms fuseone-gw=${g:-timeout}ms"
  curl -fsS -o /dev/null -X DELETE "$ADMIN/apisix/admin/routes/$id" -H "X-API-KEY: $KEY"
done
