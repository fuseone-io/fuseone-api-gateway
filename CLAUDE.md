# FuseOne API Gateway

Modern dashboard and control plane for fuseone-gw, our Rust API gateway.

## Architecture

- **Backend**: Go (Gin + pgx/v5 + Viper) at `backend/`
- **Frontend**: Next.js 16 (App Router) + shadcn/ui (radix-nova) at `frontend/`
- **Database**: PostgreSQL 16 (gateway configuration per environment, users, roles, audit, settings)
- **Gateway**: fuseone-gw at `gateway/` (Rust/Pingora), fed by the backend's `control-plane` over gRPC with mTLS; no etcd. APISIX only runs in the conformance bench (`gateway/bench`).

## Development

```bash
# Start infrastructure
make infra  # docker compose up (PostgreSQL)
make infra-gw  # control plane + fuseone-gw, after the backend migrated

# Backend (separate terminal)
make backend  # uses air for hot reload

# Frontend (separate terminal)
make frontend  # pnpm dev
```

Create and review a local `.env` from `.env.example`. Export its settings in each development terminal as shown in the README.

## Conventions

### Backend (Go)
- Entry point: `backend/cmd/gateway-api/main.go`
- Clean architecture: `handler/` → `service/` → `repository/`
- Gateway resources: `internal/service/apisix_client.go` (generic CRUD in the Admin API's shape, served from the gateway config store in Postgres; the type keeps its older name, no request leaves the process)
- All handlers use `handler.APISIXResourceHandler` for gateway resources
- JWT auth middleware at `internal/middleware/auth.go`
- RBAC permissions: `{resource}:read` and `{resource}:write`
- Audit logging via `middleware.AuditLogger` (async, non-blocking)
- Migrations: embedded SQL in `migrations/` directory
- Config: Viper with YAML file + env var overrides

### Frontend (Next.js)
- shadcn/ui with **radix-nova** style (see `components.json`)
- Design tokens from FuseOne brand in `src/app/globals.css`
- Primary: `#0f5fb8` (blue), Secondary: `#950fb8` (purple)
- Sidebar always dark (`#0a1628`), content follows theme
- Icons: Lucide React
- API client: `src/lib/api-client.ts` with typed `request<T>()` wrapper
- APISIX types: `src/types/apisix.ts`
- Auth types: `src/types/auth.ts`
- Route groups: `(auth)` for login, `(dashboard)` for authenticated pages
- Use pnpm as package manager
- **State management**: **Always use Zustand** for any client-side state — never use raw `useState` for shared or persistent data. This includes auth, UI preferences (sidebar, theme), fetched data shared across components, and any state that survives navigation. Store files go in `src/stores/` — one per domain (e.g., `ui-store.ts`, `auth-store.ts`). Existing stores:
  - `src/stores/ui-store.ts` — sidebar open/collapsed (persisted via cookie)

### Adding a new gateway resource
1. Backend: Create a `NewAPISIXResourceHandler(apisixClient, auditLogger, "resource_name")` in main.go
2. Backend: Register with `registerResourceRoutes(api, "apisix/resource-name", handler, "permBase")`
3. Frontend: Create page at `src/app/(dashboard)/resource-name/page.tsx`
4. Frontend: Add navigation item in `src/components/app-sidebar.tsx`

### UI Text & Branding
- **Never use "APISIX" in frontend-facing text.** Always refer to "API Gateway" instead.
- APISIX is an internal implementation detail — users see "FuseOne API Gateway" or just "API Gateway".
- Code-level references (variable names, types, API paths) may still use `apisix` (e.g., `APISIXClient`, `/api/apisix/`).

### Testing (TDD)
- **Always use Test-Driven Development (TDD):** Write tests first, then implement. Red → Green → Refactor.
- Backend: Go tests with `_test.go` files alongside source files. Run with `go test ./...`
- Frontend: Use Vitest for unit/integration tests. Test files at `__tests__/` or `*.test.ts(x)`.
- Before implementing a new feature or fixing a bug, write a failing test that describes the expected behavior.
- All PRs should include tests that cover the new/changed functionality.

### Adding shadcn components
```bash
cd frontend && pnpm dlx shadcn@latest add <component-name>
```
