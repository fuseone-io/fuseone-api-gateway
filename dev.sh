#!/usr/bin/env bash
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

set -e

BACKEND_PID=""
FRONTEND_PID=""
PORTAL_PID=""

cleanup() {
    echo ""
    echo "Shutting down..."
    [ -n "$PORTAL_PID" ] && kill "$PORTAL_PID" 2>/dev/null
    [ -n "$FRONTEND_PID" ] && kill "$FRONTEND_PID" 2>/dev/null
    [ -n "$BACKEND_PID" ] && kill "$BACKEND_PID" 2>/dev/null
    wait 2>/dev/null
    echo "Done."
}
trap cleanup EXIT INT TERM

# 1. Start infrastructure
echo "==> Starting infrastructure (PostgreSQL)..."
docker compose up -d

# 2. Wait for PostgreSQL
echo "==> Waiting for PostgreSQL..."
until docker compose exec -T postgres pg_isready -U gateway -d fuseone_gateway >/dev/null 2>&1; do
    sleep 1
done
echo "    PostgreSQL is ready."

# 3. Start backend
echo "==> Starting backend (Go) on :8080..."
cd backend
if command -v air >/dev/null 2>&1; then
    air &
else
    go run ./cmd/gateway-api &
fi
BACKEND_PID=$!
cd ..

# Wait for backend to be ready
until curl -sf http://localhost:8080/health/live >/dev/null 2>&1; do
    if ! kill -0 "$BACKEND_PID" 2>/dev/null; then
        echo "Backend exited before becoming ready. Check its log and exported settings." >&2
        BACKEND_PID=""
        exit 1
    fi
    sleep 1
done
echo "    Backend is ready."

# 4. Start frontend
echo "==> Starting frontend (Next.js) on :3000..."
cd frontend
pnpm dev &
FRONTEND_PID=$!
cd ..

# 5. Start developer portal
if [ -d "developer-portal" ] && [ -f "developer-portal/package.json" ]; then
    echo "==> Starting developer portal (Next.js) on :3001..."
    cd developer-portal
    pnpm dev &
    PORTAL_PID=$!
    cd ..
fi

echo ""
echo "============================================"
echo "  FuseOne API Gateway - Dev Environment"
echo "============================================"
echo "  Admin:     http://localhost:3000"
echo "  Portal:    http://localhost:3001"
echo "  Backend:   http://localhost:8080"
echo "  Gateway:   make infra-gw, then http://localhost:9081"
echo "  Login:     admin / changeme"
echo ""
echo "  Press Ctrl+C to stop all services"
echo "============================================"

wait
