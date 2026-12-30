#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# Tests precheck.sh against a fake docker, in throwaway kit directories.
# Never runs install.sh nor the real docker.
#   bash deploy/demo/precheck_test.sh
set -uo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
root="$(mktemp -d)"
trap 'rm -rf "$root"' EXIT
failures=0
GW_FULL="consumer-service-binding cache-start-refuse"
CP_FULL="consumer-service-binding-filter"

# The fake: images are files under $FAKE/images (their labels, as docker
# prints them), the compose selection is $FAKE/compose-images. Every call
# is logged.
mkdir -p "$root/bin"
cat >"$root/bin/docker" <<'FAKE'
#!/usr/bin/env bash
echo "$*" >>"$FAKE/calls"
case "$1 $2" in
"image inspect")
	ref="${!#}"
	f="$FAKE/images/${ref//[\/:]/_}"
	[ -f "$f" ] || { echo "Error: No such image: $ref" >&2; exit 1; }
	cat "$f"
	;;
"compose config")
	[ -f "$FAKE/compose-images" ] || { echo "required variable TAG is missing a value" >&2; exit 1; }
	cat "$FAKE/compose-images"
	;;
*) echo "unexpected docker $*" >&2; exit 99 ;;
esac
FAKE
chmod +x "$root/bin/docker"

n=0
kit() { # a fresh kit with precheck.sh; sets KIT and FAKE
	n=$((n + 1))
	KIT="$root/kit$n"
	FAKE="$root/fake$n"
	mkdir -p "$KIT" "$FAKE/images"
	cp "$here/precheck.sh" "$KIT/" 2>/dev/null || true
	export FAKE
}
image() { # name tag labels-json
	printf '%s\n' "$3" >"$FAKE/images/fuseone-gw-demo_$1_$2"
}
labels() { # gw-value cp-value tag
	image fuseone-gw "$3" "{\"io.fuseone.gw.capabilities\":\"$1\"}"
	image control-plane "$3" "{\"io.fuseone.cp.capabilities\":\"$2\"}"
}
compose_images() { # tag
	printf '%s\n' postgres:16-alpine "fuseone-gw-demo/control-plane:$1" "fuseone-gw-demo/fuseone-gw:$1" \
		"fuseone-gw-demo/backend:$1" "caddy@sha256:4c6e" python:3.13-alpine >"$FAKE/compose-images"
}
run() { # args...: runs precheck in $KIT; sets OUT, ERR, CODE
	OUT="$(cd "$KIT" && PATH="$root/bin:$PATH" bash ./precheck.sh "$@" 2>"$FAKE/err")"
	CODE=$?
	ERR="$(cat "$FAKE/err")"
}
snapshot() { (cd "$KIT" && find . -printf '%p %y %l %s %m\n' | sort && find . -type f -exec sha256sum {} + | sort); }
ok() { # name: the run passed and printed the tag
	if [ "$CODE" = 0 ] && [ "$OUT" = "$2" ]; then echo "PASS $1"; else
		echo "FAIL $1: code $CODE, out '$OUT', err '$ERR'"; failures=$((failures + 1)); fi
}
refused() { # name pattern: the run failed saying pattern
	if [ "$CODE" != 0 ] && [ -z "$OUT" ] && grep -q -- "$2" <<<"$ERR"; then echo "PASS $1"; else
		echo "FAIL $1: code $CODE, out '$OUT', err '$ERR'"; failures=$((failures + 1)); fi
}
check() { # name condition...
	if "${@:2}"; then echo "PASS $1"; else echo "FAIL $1"; failures=$((failures + 1)); fi
}

# --- images ----------------------------------------------------------------
kit; labels "$GW_FULL" "$CP_FULL" t1
run t1; ok "both images declare what is needed" t1

kit; labels "consumer-service-binding cache-start-refuse extra-later" "$CP_FULL other" t1
run t1; ok "later tokens are accepted" t1

kit; image fuseone-gw t1 'null'; image control-plane t1 'null'
run t1; refused "an image before the binding is refused" "fuseone-gw-demo/fuseone-gw:t1"

kit; labels "consumer-service-binding" "$CP_FULL" t1
run t1; refused "a gateway without cache-start-refuse is refused" "cache-start-refuse"

kit; labels "consumer-service-binding-x cache-start-refuse" "$CP_FULL" t1
run t1; refused "tokens match exactly" "consumer-service-binding"

kit; labels "$GW_FULL" "consumer-service-binding" t1
run t1; refused "a control plane without the filter is refused" "control-plane:t1"

kit; labels "$GW_FULL" "" t1; image control-plane t1 '{}'
run t1; refused "a control plane without labels is refused" "control-plane:t1"

kit; image fuseone-gw t1 "{\"io.fuseone.gw.capabilities\":\"$GW_FULL\"}"
run t1; refused "a missing image is refused" "control-plane:t1"

kit; labels "$GW_FULL" "$CP_FULL" t1; image fuseone-gw t1 'garbage {'
run t1; refused "an inconclusive inspection is refused" "fuseone-gw:t1"

# Same tag, another build: what matters is the image the tag names now.
kit; labels "$GW_FULL" "$CP_FULL" t1; labels "$GW_FULL" "" t2
run t2; refused "the tag given is the one checked" "control-plane:t2"

kit; labels "$GW_FULL" "$CP_FULL" t1
run 't1;rm -rf /'; refused "a tag outside docker's grammar is refused" "tag"
run; refused "without a tag nor an installation it asks for one" "tag"

# --- the tag of the existing installation -----------------------------------
kit; labels "$GW_FULL" "$CP_FULL" t3
printf 'TAG=t3\nPOSTGRES_PASSWORD=s3cret-pg\n' >"$KIT/.env"
run; ok "without an argument the installed tag is checked" t3
check "the environment is not printed" bash -c "! grep -q s3cret <<<'$OUT$ERR'"
labels "$GW_FULL" "" t4
run t4; refused "an argument wins over the installed tag" "control-plane:t4"

# --- the compose selection ---------------------------------------------------
kit; labels "$GW_FULL" "$CP_FULL" t5; compose_images t5
run --compose t5; ok "compose selects the images checked" t5
compose_images t6
run --compose t5; refused "compose selecting another tag is refused" "compose"
rm "$FAKE/compose-images"
run --compose t5; refused "a compose that cannot resolve is refused" "compose"
printf '%s\n' "fuseone-gw-demo/fuseone-gw:t5" >"$FAKE/compose-images"
run --compose t5; refused "compose without the control plane image is refused" "compose"

# --- the cache ----------------------------------------------------------------
cachekit() { kit; labels "$GW_FULL" "$CP_FULL" c; }
cachekit; mkdir -p "$KIT/cache"; printf '{"config":"fo_secret_key"}' >"$KIT/cache/config.json"
printf 'mmdb' >"$KIT/cache/config.geoip.mmdb"
before="$(snapshot)"
run c; ok "a regular cache in a real directory passes" c
check "the cache is not printed" bash -c "! grep -q fo_secret <<<'$OUT$ERR'"
check "nothing changed, GeoIP included" test "$before" = "$(snapshot)"

cachekit; mkdir -p "$root/elsewhere$n"; ln -s "$root/elsewhere$n" "$KIT/cache"
run c; refused "a cache directory that is a link is refused" "cache"
check "the link is kept" test -L "$KIT/cache"

cachekit; printf 'x' >"$KIT/cache"
run c; refused "a cache that is not a directory is refused" "cache"

cachekit; mkdir -p "$KIT/cache"; ln -s "$KIT/missing.json" "$KIT/cache/config.json"
run c; refused "a broken link as the cache is refused" "config.json"
check "the broken link is kept" test -L "$KIT/cache/config.json"

cachekit; mkdir -p "$KIT/cache"; printf '{}' >"$KIT/real.json"; ln -s ../real.json "$KIT/cache/config.json"
run c; refused "a link to a file as the cache is refused" "config.json"

cachekit; mkdir -p "$KIT/cache/config.json"
run c; refused "a directory as the cache is refused" "config.json"

cachekit; mkdir -p "$KIT/cache"; mkfifo "$KIT/cache/config.json"
run c; refused "a FIFO as the cache is refused" "config.json"

# --- the kit -------------------------------------------------------------------
service() { awk -v s="  $1:" '$0 == s {on = 1; next} on && /^  [a-z]/ {exit} on' "$here/compose.yaml"; }
check "the gateway refuses to start from its cache" \
	grep -qxF '    command: ["--control-plane-cache-start=refuse"]' <(service fuseone-gw)
check "the log store keeps its command" grep -qxF '    command: ["logs", "serve"]' <(service logstore)
first() { grep -n -m1 -E "$1" "$here/install.sh" | cut -d: -f1; }
ordered() { # name earlier-pattern later-pattern
	local a b; a="$(first "$2")"; b="$(first "$3")"
	check "$1" test -n "$a" -a -n "$b" -a "${a:-0}" -lt "${b:-0}"
}
ordered "install.sh runs the precheck before anything changes" '\./precheck\.sh "' \
	'docker compose|cat >\.env|sed -i|firewall/apply|install -d|^\. \./\.env'
ordered "install.sh checks the compose selection before compose up" '\./precheck\.sh --compose' 'docker compose up'
check "install.sh does not take TAG from the shell" grep -qx 'unset TAG' "$here/install.sh"

# --- nothing but inspection -----------------------------------------------------
check "docker is only asked to inspect" bash -c \
	"! cat '$root'/fake*/calls | grep -v -E '^(image inspect --format \{\{json \.Config\.Labels\}\} fuseone-gw-demo/(fuseone-gw|control-plane):[A-Za-z0-9_.-]+|compose config --images)$'"

echo
if [ "$failures" = 0 ]; then echo "all passed"; else echo "$failures failed"; exit 1; fi
