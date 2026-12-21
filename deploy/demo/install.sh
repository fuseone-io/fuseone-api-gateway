#!/usr/bin/env bash
# Installs or updates the demo in place; safe to run again.
#   ./install.sh <image tag>     (the tag ship.sh loaded, e.g. a git short sha)
#
# Keeps .env (secrets) and certs/ from earlier runs. Never touches anything
# outside this directory except its own nftables table and systemd unit.
set -euo pipefail
cd "$(dirname "$0")"
[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 1; }
tag="${1:-}"

secret() { python3 -c "import secrets; print(secrets.token_hex($1))"; }

if [ ! -f .env ]; then
	[ -n "$tag" ] || { echo "first install: pass the image tag" >&2; exit 1; }
	umask 077
	cat >.env <<ENV
TAG=$tag
POSTGRES_PASSWORD=$(secret 24)
APISIX_ADMIN_KEY=$(secret 24)
APISIX_KEYRING=$(secret 8)
JWT_SECRET=$(secret 32)
SECRET_ENCRYPTION_KEY=$(secret 32)
ADMIN_PASSWORD=$(secret 12)
LOADGEN_RPS=5
ENV
	echo "generated .env"
elif [ -n "$tag" ]; then
	sed -i "s/^TAG=.*/TAG=$tag/" .env
fi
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

# Control plane PKI. The CA key never leaves this directory (root, 0600) and
# is mounted in no long-running container. Containers run as uid 65532.
. ./.env
cp_image="fuseone-gw-demo/control-plane:$TAG"
cli() { docker run --rm --user 0 --cap-drop ALL --network none -v "$PWD/pki:/pki" "$cp_image" "$@"; }
install -d -m 700 pki
[ -f pki/ca.crt ] || cli ca init --dir /pki --name "FuseOne demo control plane CA"
[ -f pki/server.crt ] || cli server-cert --dir /pki --hosts control-plane
chown 65532 pki/server.key

# Everything but the data plane first: it needs its certificate, which needs
# the database migrated (by the backend).
docker compose up -d --remove-orphans $(docker compose config --services | grep -vx fuseone-gw)
docker compose --profile bootstrap run --rm bootstrap
# The bootstrap writes the comparison rule straight to APISIX: copy the whole
# environment into Postgres (idempotent; later console changes write through).
docker compose run --rm --no-deps control-plane import --env default

install -d -m 700 dp
if [ ! -f dp/demo-gw.crt ]; then
	docker compose run --rm --no-deps --user 0 -v "$PWD/pki/ca.key:/pki/ca.key:ro" -v "$PWD/dp:/dp" \
		control-plane dp issue --env default --name demo-gw --out /dp
fi
chown -R 65532 dp
docker compose up -d --remove-orphans

umask 077
cat >credentials.txt <<CRED
Console    https://gateway-console.fuseone.io   (Cloudflare Access, then)
           user: admin   password: $ADMIN_PASSWORD
Portal     https://gateway-developers.fuseone.io
APISIX     https://gateway-demo.fuseone.io
fuseone-gw https://gateway-next.fuseone.io
Comparison docker compose exec logsink wget -qO- 127.0.0.1:8080/summary
Data planes docker compose run --rm --no-deps control-plane dp list --env default
CRED
echo "done: see credentials.txt"
