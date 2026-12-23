#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# Switches the demo to another image tag (after ship.sh loaded it).
#   ./update.sh <image tag>
set -euo pipefail
[ -n "${1:-}" ] || { echo "usage: $0 <image tag>" >&2; exit 1; }
exec "$(dirname "$0")/install.sh" "$1"
