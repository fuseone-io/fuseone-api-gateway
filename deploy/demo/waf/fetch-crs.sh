#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# Fetches the OWASP Core Rule Set release in crs.pin into crs/, checked
# against its SHA-256 (the release and digest coraza-rs pins). Run on the
# host by install.sh: the containers have no internet. Safe to run again.
set -euo pipefail
cd "$(dirname "$0")"
read -r version sha <crs.pin
case "$version" in v[0-9]*.[0-9]*.[0-9]*) ;; *) echo "crs.pin: bad version $version" >&2; exit 1 ;; esac
[ "${#sha}" = 64 ] || { echo "crs.pin: bad sha256" >&2; exit 1; }
if [ "$(cat crs/.version 2>/dev/null)" = "$version $sha" ]; then
	exit 0
fi
release="${version#v}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
curl --fail --silent --show-error --location --retry 3 --output "$tmp/crs.tar.gz" \
	"https://github.com/coreruleset/coreruleset/releases/download/$version/coreruleset-$release-minimal.tar.gz"
echo "$sha  $tmp/crs.tar.gz" | sha256sum --check --strict --quiet
mkdir "$tmp/crs"
tar -xzf "$tmp/crs.tar.gz" -C "$tmp/crs" --strip-components=1 --no-same-owner --no-same-permissions \
	"coreruleset-$release/rules" "coreruleset-$release/crs-setup.conf.example" "coreruleset-$release/LICENSE"
echo "$version $sha" >"$tmp/crs/.version"
chmod -R a+rX "$tmp/crs"
rm -rf crs.old
[ ! -d crs ] || mv crs crs.old
mv "$tmp/crs" crs
rm -rf crs.old
echo "CRS $version in $(pwd)/crs"
