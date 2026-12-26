#!/bin/bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

# =============================================================================
# FuseOne API Gateway - Deployment Helper
# =============================================================================

set -euo pipefail

RELEASE_NAME="${1:-fuseone}"
NAMESPACE="${2:-fuseone}"
VALUES_FILE="${3:-}"
CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)/charts/fuseone"

usage() {
  cat <<EOF
Usage: $0 [release-name] [namespace] [values-file] [additional Helm flags...]

Paths are relative to the current directory. A bare filename also
looks in the chart directory. Supply the real Secret names and address.

Deployment modes:

  1. Console (default):
     $0

  2. Console, control plane and data planes for an existing environment:
     $0 fuseone fuseone values-fuseone-gw.yaml --set controlPlane.pki.existingSecret=cp-pki --set gateway.certificate.existingSecret=dp-default
     For the first install, use --set gateway.enabled=false in place of
     the gateway certificate. Issue it after the environment exists.

  3. Gateway Only (data planes of a control plane elsewhere):
     $0 edge edge values-gateway-only.yaml --set gateway.certificate.existingSecret=dp-edge --set gateway.controlPlane.address=cp.example.com:9443

  4. With ClickHouse Analytics:
     $0 fuseone fuseone values-with-clickhouse.yaml

Examples:
  $0                                    # Console in 'fuseone' namespace
  $0 fuseone production                 # Console in 'production' namespace
  $0 fuseone fuseone my-values.yaml     # Custom values
EOF
}

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
  usage
  exit 0
fi

echo "==================================================================="
echo "  FuseOne API Gateway - Deploying"
echo "==================================================================="
echo "  Release:   ${RELEASE_NAME}"
echo "  Namespace: ${NAMESPACE}"
echo "  Chart:     ${CHART_DIR}"
echo "==================================================================="

# Resolve the profile before changing anything in the cluster.
if [[ -n "$VALUES_FILE" ]]; then
  if [[ "$VALUES_FILE" != */* && ! -e "$VALUES_FILE" ]]; then
    VALUES_FILE="$CHART_DIR/$VALUES_FILE"
  fi
  if [[ ! -f "$VALUES_FILE" || ! -r "$VALUES_FILE" ]]; then
    echo "Cannot read values file: $VALUES_FILE" >&2
    exit 1
  fi
fi

# Create namespace
kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -

# Update chart dependencies
echo ""
echo "==> Updating chart dependencies..."
helm dependency update "${CHART_DIR}"

# Keep file paths and Helm overrides as individual arguments.
args=(upgrade --install "$RELEASE_NAME" "$CHART_DIR"
  --namespace "$NAMESPACE" --create-namespace --wait --timeout 10m)
if [[ -n "$VALUES_FILE" ]]; then
  args+=(-f "$VALUES_FILE")
fi

echo ""
echo "==> Deploying..."
helm "${args[@]}" "${@:4}"

echo ""
echo "==> Deployment complete!"
echo ""
kubectl get pods -n "${NAMESPACE}" -l "app.kubernetes.io/instance=${RELEASE_NAME}"
