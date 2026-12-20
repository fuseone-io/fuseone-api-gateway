#!/usr/bin/env bash
# Send identical requests to both gateways and compare status codes.
set -uo pipefail
A=${A:-http://127.0.0.1:19080}
G=${G:-http://127.0.0.1:29080}
fail=0
check() { # name, curl args...
  local name=$1; shift
  local a g
  a=$(curl -s -o /dev/null -w '%{http_code}' "$A$@")
  g=$(curl -s -o /dev/null -w '%{http_code}' "$G$@")
  if [[ $a == "$g" ]]; then printf '  ok   %-34s %s\n' "$name" "$a"
  else printf '  DIFF %-34s apisix=%s fuseone-gw=%s\n' "$name" "$a" "$g"; fail=1; fi
}
check "unknown route -> 404"           /nope
check "plain -> 200"                   /bench/plain
check "auth without key -> 401"        /bench/auth
check "auth wrong key -> 401"          /bench/auth -H 'apikey: wrong'
check "auth header key -> 200"         /bench/auth -H 'apikey: bench-key'
check "auth query key -> 200"          "/bench/auth?apikey=bench-key"
check "full (auth+limit+rewrite) -> 200" /bench/full/x -H 'apikey: bench-key'
check "limited #1 -> 200"              /conf/limited
check "limited #2 -> 200"              /conf/limited
check "limited #3 -> 429"              /conf/limited
check "rewrite prefix -> 200"          /conf/old/users?id=7
check "method POST plain -> 200"       /bench/plain -X POST
exit $fail
