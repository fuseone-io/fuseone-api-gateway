#!/usr/bin/env bash
# Copies the root LICENSE and NOTICE into each image's build context (Docker
# cannot read outside it). With --check, fails if a copy is missing or stale.
set -euo pipefail
cd "$(dirname "$0")/.."
status=0
for dir in backend event-gateway frontend developer-portal gateway custom-plugins/apisix; do
	for file in LICENSE NOTICE; do
		if [ "${1:-}" = --check ]; then
			cmp -s "$file" "$dir/$file" || { echo "$dir/$file differs from $file: run scripts/licenses.sh" >&2; status=1; }
		else
			cp "$file" "$dir/$file"
		fi
	done
done
exit $status
