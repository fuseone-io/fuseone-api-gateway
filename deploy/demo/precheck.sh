#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# Checks, before install.sh changes anything, what the demo is about to run:
#   ./precheck.sh [tag]            the images of tag (default: TAG in .env)
#   ./precheck.sh --planned [tag]  also check the model before writing .env
#   ./precheck.sh --compose tag    check again with the actual environment
# Prints the tag checked. Changes nothing; prints no configuration, no
# environment and no cache content.
#
# The gateway image must enforce the service binding and refuse to start
# from its cache (compose.yaml asks it to: only a snapshot from the control
# plane starts it, on every start, Docker's restarts included). The control
# plane image must filter each stream by what its data plane enforces. An
# image without its label (before the binding, or of unknown origin) is
# refused: see README.md before moving to an earlier version.
set -euo pipefail
cd "$(dirname "$0")"

refuse() {
	printf 'precheck: %s\n' "$*" >&2
	exit 1
}

compose=
case "${1:-}" in
--planned | --compose) compose="$1"; shift ;;
esac
[ "$#" -le 1 ] || refuse "expected one image tag"
tag="${1:-}"
if [ -z "$tag" ] && [ -f .env ]; then
	tag="$(sed -n 's/^TAG=//p' .env | tail -n 1)"
fi
[ -n "$tag" ] || refuse "no image tag: pass the one ship.sh loaded"
[[ "$tag" =~ ^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$ ]] || refuse "the image tag is not a docker tag"

# declares <image> <label> <token>...: the image's label holds every token.
declares() {
	local ref="$1" label="$2" labels
	shift 2
	labels="$(docker image inspect --format '{{json .Config.Labels}}' "$ref" 2>/dev/null)" ||
		refuse "$ref: no such image, or it cannot be inspected"
	local code=0
	python3 -I -c '
import json, sys
try:
    labels = json.loads(sys.stdin.read())
except ValueError:
    sys.exit(2)
if labels is None:
    labels = {}
if not isinstance(labels, dict):
    sys.exit(2)
value = labels.get(sys.argv[1], "")
if not isinstance(value, str):
    sys.exit(2)
sys.exit(0 if set(sys.argv[2:]) <= set(value.split(" ")) else 1)
' "$label" "$@" <<<"$labels" || code=$?
	case "$code" in
	0) ;;
	1) refuse "$ref does not declare $label $*: ship this kit's images for $tag, or see README.md for an earlier version" ;;
	*) refuse "$ref: its labels cannot be read" ;;
	esac
}

declares "fuseone-gw-demo/fuseone-gw:$tag" io.fuseone.gw.capabilities consumer-service-binding cache-start-refuse
declares "fuseone-gw-demo/control-plane:$tag" io.fuseone.cp.capabilities consumer-service-binding-filter

# Only render the model. Do not print or persist it: it includes secrets.
# The first run must also work before the installer creates the .env file.
model() {
	if [ "$compose" = --planned ]; then
		TAG="$tag" POSTGRES_PASSWORD=precheck docker compose config --format json
	else
		docker compose config --format json
	fi
}

if [ -n "$compose" ]; then
	# An image list cannot identify the gateway: logstore uses its image too.
	# Check the services after interpolation and any Compose overrides.
	if ! model 2>/dev/null | python3 -I -c '
import json, os, sys

def matches(service, image):
    return (service.get("image") == "fuseone-gw-demo/" + image + ":" + sys.argv[1]
            and service.get("entrypoint") is None)

def valid(services):
    gw = services["fuseone-gw"]
    cp = services["control-plane"]
    checked = {gw["image"], cp["image"]}
    # A shared image (logstore) must also stay local.
    for service in services.values():
        if service.get("image") in checked and service.get("pull_policy") != "never":
            return False
    env = gw["environment"]
    cache = [v for v in gw["volumes"] if v["target"] == "/cache"]
    return (matches(gw, "fuseone-gw") and matches(cp, "control-plane")
            and gw.get("command") == ["--control-plane-cache-start=refuse"]
            and cp.get("command") in (None, ["serve"])
            and env.get("FUSEONE_GW_CONTROL_PLANE") == "control-plane:9443"
            and env.get("FUSEONE_GW_CONTROL_PLANE_CACHE") == "/cache/config.json"
            and len(cache) == 1 and cache[0].get("type") == "bind"
            and cache[0].get("source") == os.path.join(os.getcwd(), "cache"))

sys.exit(0 if valid(json.load(sys.stdin)["services"]) else 1)
' "$tag" 2>/dev/null; then
		refuse "compose must resolve the demo gateway and control plane for $tag: check the images, pull policies, commands, endpoint and cache mount"
	fi
fi

# The cache the gateway starts from: a real directory and a regular file,
# or nothing. Never a link (even a broken one) or a special file. Nothing
# is removed: GeoIP's database beside it stays too.
why="$(python3 -I -c '
import os, stat, sys
for path, kind, ok in (("cache", "a directory", stat.S_ISDIR),
                       ("cache/config.json", "a regular file", stat.S_ISREG)):
    try:
        mode = os.lstat(path).st_mode
    except FileNotFoundError:
        break
    except OSError as e:
        sys.exit(f"{path} cannot be inspected ({e.strerror})")
    if not ok(mode):
        sys.exit(f"{path} must be {kind}, not a link or a special file: check it with the gateway stopped; nothing was changed")
' 2>&1)" || refuse "$why"

echo "$tag"
