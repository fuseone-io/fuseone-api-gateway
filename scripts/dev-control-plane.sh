#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0
#
# Prepares the dev control plane, in .dev/ (git-ignored), once:
#   .dev/pki  the CA and the server certificate for "control-plane"
#   .dev/dp   the data plane certificate of the environment (default: default)
# Run after the backend has applied its migrations (make backend), then:
#   docker compose --profile fuseone-gw up -d
# Development only: the keys are made world-readable for the containers'
# non-root user (uid 65532).
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
dev="$root/.dev"
env_slug=${ENV_SLUG:-default}
export DATABASE_URL=${DATABASE_URL:-postgres://gateway:gateway@localhost:5432/fuseone_gateway?sslmode=disable}

cpcli() { (cd "$root/backend" && go run ./cmd/control-plane "$@"); }

mkdir -p "$dev/pki" "$dev/dp"
# Only the container mounts need access to the files below this directory.
chmod 700 "$dev"
[ -f "$dev/pki/ca.crt" ] || cpcli ca init --dir "$dev/pki" --name "FuseOne dev control plane CA"
[ -f "$dev/pki/server.crt" ] || cpcli server-cert --dir "$dev/pki" --hosts control-plane,localhost,127.0.0.1
cert="$dev/dp/dev-gw.crt"
if [ -f "$cert" ]; then
    # A cached certificate may be for a different environment or for an
    # earlier copy of the database. Never silently serve the wrong one.
    serial=$(openssl x509 -in "$cert" -noout -serial | cut -d= -f2 | tr 'A-F' 'a-f')
    if ! openssl verify -purpose sslclient -CAfile "$dev/pki/ca.crt" "$cert" >/dev/null ||
       ! test -s "$dev/dp/dev-gw.key" || ! cmp -s "$dev/pki/ca.crt" "$dev/dp/ca.crt" ||
       ! cpcli dp list --env "$env_slug" | awk -v serial="$serial" '
           $1 == "dev-gw" && ("x" $2) == ("x" serial) && $4 == "active" {found=1}
           END {exit !found}'; then
        echo "The cached dev-gw certificate is unusable for '$env_slug'. Check ENV_SLUG and the database, then move .dev/dp aside before reissuing." >&2
        exit 1
    fi
else
    cpcli dp issue --dir "$dev/pki" --env "$env_slug" --name dev-gw --out "$dev/dp"
fi
chmod 644 "$dev/pki/server.key" "$dev/dp/dev-gw.key"

echo "control plane ready in $dev: docker compose --profile fuseone-gw up -d"
echo "the gateway serves the '$env_slug' environment on :9081; set its engine to"
echo "fuseone-gw in Settings > Environments for the console to write Postgres alone"
