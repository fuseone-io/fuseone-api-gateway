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
Usage: $0 [release-name] [namespace] [values-file]

Deployment modes:

  1. Console (default):
     $0

  2. Console, control plane and fuseone-gw data planes (set the PKI
     Secrets in the values file, see values-fuseone-gw.yaml):
     $0 fuseone fuseone values-fuseone-gw.yaml

  3. Gateway Only (data planes of a control plane elsewhere):
     $0 edge edge values-gateway-only.yaml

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

# Create namespace
kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -

# Update chart dependencies
echo ""
echo "==> Updating chart dependencies..."
helm dependency update "${CHART_DIR}"

# Build helm command
HELM_CMD="helm upgrade --install ${RELEASE_NAME} ${CHART_DIR} \
  --namespace ${NAMESPACE} \
  --create-namespace \
  --wait \
  --timeout 10m"

if [[ -n "${VALUES_FILE}" ]]; then
  HELM_CMD="${HELM_CMD} -f ${VALUES_FILE}"
fi

# Deploy
echo ""
echo "==> Deploying..."
eval "${HELM_CMD}"

echo ""
echo "==> Deployment complete!"
echo ""
kubectl get pods -n "${NAMESPACE}" -l "app.kubernetes.io/instance=${RELEASE_NAME}"
