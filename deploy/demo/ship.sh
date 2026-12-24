#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# Run from a workstation at the repo root: builds the demo images, loads them
# on the demo host over ssh and copies this kit to /opt/fuseone-api-gateway.
# Nothing is built on the server and nothing goes through a registry.
#   SSH="ssh -i ~/.ssh/key root@host" deploy/demo/ship.sh [tag]
# Then on the host: /opt/fuseone-api-gateway/install.sh <tag>
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
tag="${1:-$(git rev-parse --short HEAD)}"
ssh_cmd="${SSH:?set SSH, e.g. SSH='ssh -i ~/.ssh/id_ed25519 root@demo-host'}"
dest=/opt/fuseone-api-gateway

build() { docker build -q -t "fuseone-gw-demo/$1:$tag" "${@:2}"; }
if [ -z "${NO_BUILD:-}" ]; then
	build apisix custom-plugins/apisix
	build backend backend
	build frontend --build-arg NEXT_PUBLIC_API_URL=https://gateway-console.fuseone.io frontend
	build developer-portal --build-arg NEXT_PUBLIC_API_URL=https://gateway-developers.fuseone.io developer-portal
	build fuseone-gw gateway
	build control-plane --target control-plane backend
fi

images=()
for s in apisix backend frontend developer-portal fuseone-gw control-plane; do images+=("fuseone-gw-demo/$s:$tag"); done
docker save "${images[@]}" | gzip -1 | $ssh_cmd 'gunzip | docker load'

$ssh_cmd "install -d -m 755 $dest"
tar -C deploy/demo --exclude=.env --exclude=certs --exclude=generated --exclude=credentials.txt \
	--exclude=pki --exclude=dp --exclude=cache --exclude=logs --exclude=waf/crs -cf - . |
	$ssh_cmd "tar -C $dest --no-same-owner -xf -"
echo "shipped $tag; on the host: $dest/install.sh $tag"
