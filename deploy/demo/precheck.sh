#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# Checks, before install.sh changes anything, what the demo is about to run:
#   ./precheck.sh [tag]            the images of tag (default: TAG in .env)
#   ./precheck.sh --compose tag    and that compose selects those images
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
if [ "${1:-}" = --compose ]; then
	compose=1
	shift
fi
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

if [ -n "$compose" ]; then
	images="$(docker compose config --images 2>/dev/null)" ||
		refuse "compose cannot resolve its images"
	for s in fuseone-gw control-plane; do
		grep -qxF "fuseone-gw-demo/$s:$tag" <<<"$images" ||
			refuse "compose does not select fuseone-gw-demo/$s:$tag (TAG set in the shell?)"
	done
	while IFS= read -r ref; do
		case "$ref" in
		fuseone-gw-demo/fuseone-gw:* | fuseone-gw-demo/control-plane:*)
			[ "${ref#*:}" = "$tag" ] || refuse "compose selects $ref besides the tag checked"
			;;
		esac
	done <<<"$images"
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
