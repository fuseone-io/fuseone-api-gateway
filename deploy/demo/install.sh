#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# Installs or updates the demo in place; safe to run again.
#   ./install.sh <image tag>     (the tag ship.sh loaded, e.g. a git short sha)
#   ./install.sh                 (again, on the installed tag)
#
# Keeps .env (secrets) and certs/ from earlier runs. Never touches anything
# outside this directory except its own nftables table and systemd unit.
set -euo pipefail
cd "$(dirname "$0")"
[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 1; }
# Compose takes a TAG from the shell over .env: only this run picks the tag.
unset TAG
# Before anything changes: the images about to run, of the tag given or
# installed, and the cache the gateway starts from (see precheck.sh).
tag="$(./precheck.sh --planned "${1:-}")"

secret() { python3 -c "import secrets; print(secrets.token_hex($1))"; }

# Old kits generated APISIX_ADMIN_KEY. Stop before touching the tag,
# firewall or containers if any environment still needs the old services.
if [ -f .env ] && grep -q '^APISIX_ADMIN_KEY=' .env; then
    if ! pending=$(docker compose exec -T postgres psql -XAt -v ON_ERROR_STOP=1 \
        -U gateway -d fuseone_gateway \
        -c "SELECT quote_literal(slug) FROM environments WHERE engine = 'apisix' ORDER BY slug"); then
        echo "Cannot verify the old installation. Keep APISIX running and check PostgreSQL." >&2
        exit 1
    fi
    if [ -n "$pending" ]; then
        printf 'Migrate these environments on the previous release before upgrading (see README.md)\n%s\n' "$pending" >&2
        exit 1
    fi
fi

if [ ! -f .env ]; then
	umask 077
	cat >.env <<ENV
TAG=$tag
POSTGRES_PASSWORD=$(secret 24)
JWT_SECRET=$(secret 32)
SECRET_ENCRYPTION_KEY=$(secret 32)
ADMIN_PASSWORD=$(secret 12)
LOADGEN_RPS=5
ENV
	echo "generated .env"
else
	sed -i "s/^TAG=.*/TAG=$tag/" .env
fi
# added after the first installs: certificate keys sealed for the control plane
grep -q '^GATEWAY_CONFIG_KEY=' .env || echo "GATEWAY_CONFIG_KEY=$(secret 32)" >>.env
# added with the log store: the console's and the data plane's tokens
grep -q '^LOGSTORE_QUERY_TOKEN=' .env || echo "LOGSTORE_QUERY_TOKEN=$(secret 24)" >>.env
grep -q '^LOGSTORE_INGEST_TOKEN=' .env || echo "LOGSTORE_INGEST_TOKEN=$(secret 24)" >>.env
chmod 600 .env

# The Cloudflare Origin CA certificate (*.fuseone.io) the other demos use.
if [ ! -f certs/origin.pem ]; then
	src="${CERT_SOURCE:-/opt/artex/certs}"
	install -d -m 700 certs
	install -m 644 "$src/origin.pem" certs/origin.pem
	install -m 600 "$src/origin.key" certs/origin.key
	echo "copied origin certificate from $src"
fi

./firewall/apply.sh

# The WAF's Core Rule Set, from the host (the containers have no internet).
./waf/fetch-crs.sh

# Control plane PKI. The CA key never leaves this directory (root, 0600) and
# is mounted in no long-running container. Containers run as uid 65532.
. ./.env
cp_image="fuseone-gw-demo/control-plane:$TAG"
cli() { docker run --rm --user 0 --cap-drop ALL --network none -v "$PWD/pki:/pki" "$cp_image" "$@"; }
install -d -m 700 pki
[ -f pki/ca.crt ] || cli ca init --dir /pki --name "FuseOne demo control plane CA"
[ -f pki/server.crt ] || cli server-cert --dir /pki --hosts control-plane
chown 65532 pki/server.key
# The data plane's certificate and its configuration cache. Made before any
# `compose up`: caddy depends on fuseone-gw, and Docker would create missing
# bind-mount sources as root.
install -d -m 700 dp
install -d -m 700 -o 65532 cache
# The log store's write-ahead log and files.
install -d -m 700 -o 65532 logs

# What compose resolves is what was checked, right before it starts anything.
./precheck.sh --compose "$tag" >/dev/null

# Everything but the data plane first: it needs its certificate, which needs
# the database migrated (by the backend). (caddy still pulls fuseone-gw in;
# it restarts until its certificate exists.)
docker compose up -d --remove-orphans $(docker compose config --services | grep -vx fuseone-gw)
docker compose --profile bootstrap run --rm bootstrap
# One-shot control plane commands against the database. Not `compose run`:
# that would take the service's fixed address, which the service holds.
db_cli() {
	docker run --rm --user 0 --cap-drop ALL --dns-search . --network fuseone-gw-demo_data \
		-e DATABASE_URL="postgres://gateway:$POSTGRES_PASSWORD@postgres:5432/fuseone_gateway?sslmode=disable" \
		-v "$PWD/pki/ca.crt:/pki/ca.crt:ro" "$@"
}

if [ ! -f dp/demo-gw.crt ]; then
	db_cli -v "$PWD/pki/ca.key:/pki/ca.key:ro" -v "$PWD/dp:/dp" "$cp_image" \
		dp issue --env default --name demo-gw --out /dp
fi
chown -R 65532 dp
docker compose up -d --remove-orphans
# Caddyfile is mounted as a file: a new copy is a new inode the running
# container does not see. Recreate caddy when its copy differs.
docker compose exec -T caddy cat /etc/caddy/Caddyfile | cmp -s - Caddyfile ||
	docker compose up -d --force-recreate --no-deps caddy

umask 077
cat >credentials.txt <<CRED
Console    https://gateway-console.fuseone.io   (Cloudflare Access, then)
           user: admin   password: $ADMIN_PASSWORD
Portal     https://gateway-developers.fuseone.io
Gateway    https://gateway-demo.fuseone.io   (fuseone-gw; gateway-next.fuseone.io too)
Data planes docker compose exec control-plane /control-plane dp list --env default
CRED
echo "done: see credentials.txt"
