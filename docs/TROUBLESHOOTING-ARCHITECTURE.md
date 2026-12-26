# FuseOne Troubleshooting & Observability -- Technical Architecture

> Last updated: 2026-12-26

## 1. Why This Matters

Troubleshooting is the **#1 competitive gap** vs Sensedia. Enterprise clients consistently cite the ability to see "what happened to my request" as a deciding factor. Without it, debugging a gateway route requires reading raw logs, using curl with debug headers, and correlating timestamps manually. FuseOne should turn this into a **visual, click-through experience**.

---

## 2. Gateway Capabilities Available

The data plane is fuseone-gw (`gateway/`). These are the parts of it the troubleshooting views build on.

### 2.1 Data Captured Per-Request (Default Log Entry)

The logger plugins (`http-logger` and the others in `gateway/src/plugins/observability/`) share one entry format, built in `logger.rs`. Latencies are top-level, in milliseconds:

```json
{
  "client_ip": "127.0.0.1",
  "route_id": "1",
  "service_id": "1",
  "start_time": 1704067200000,
  "request": {
    "method": "GET",
    "uri": "/api/v1/users?page=1",
    "url": "http://example.com/api/v1/users?page=1",
    "querystring": { "page": "1" },
    "headers": { "host": "...", "authorization": "Bearer xxx" },
    "size": 245
  },
  "response": {
    "status": 200,
    "headers": { "content-type": "application/json" },
    "size": 1024
  },
  "server": { "hostname": "gw-1", "version": "..." },
  "upstream": "10.0.0.5:8080",
  "consumer": { "username": "acme" },
  "latency": 152,
  "upstream_latency": 120,
  "apisix_latency": 32
}
```

`apisix_latency` is the time spent in the gateway itself. The field keeps the name of the older gateway's log format, so existing log consumers and the backend's parser (`internal/handler/debug_log.go`) read it unchanged.

### 2.2 Body Capture (Conditional)

You can manually configure conditional capture on a logger. The following fragment assumes an internal, trusted source for the debug header.

```json
{
  "include_req_body": true,
  "include_req_body_expr": [["http_x_fuseone_debug", "==", "true"]],
  "include_resp_body": true,
  "include_resp_body_expr": [["http_x_fuseone_debug", "==", "true"]]
}
```

In this example the logger checks `X-FuseOne-Debug: true` before including bodies. A client can supply that header. Only use this condition if a trusted proxy strips incoming values and adds the header for authorized requests. The console debug toggle does not install these expressions.

### 2.3 Plugin Timing

fuseone-gw has no debug response headers listing the executed plugins. Instead, the `fuseone-timing` plugin times the request's phases and each plugin on a route that carries it, and `opentelemetry` sends those times as `fuseone.*` span attributes to the backend's trace view (`POST /v1/traces`).

### 2.4 Prometheus Metrics

Each data plane serves `/metrics` on port 9091 (`FUSEONE_GW_METRICS_LISTEN`). The backend's scrapers (`internal/service/metrics_scraper.go`, `ai_metrics_scraper.go`) read these families. Key metrics:

| Metric | Type | Use |
|---|---|---|
| `fuseone_gw_http_latency_seconds{type=request\|upstream\|gateway}` | Histogram | Latency breakdown per route, service, consumer and node |
| `fuseone_gw_http_status_total{code}` | Counter | Request counts by status, per route, service, consumer and node |
| `fuseone_gw_bandwidth_bytes_total{type=ingress\|egress}` | Counter | Bytes in/out per route, service, consumer and node |
| `fuseone_gw_llm_prompt_tokens_total`, `fuseone_gw_llm_completion_tokens_total` | Counter | LLM tokens through the AI plugins, per route, node, provider and model |
| `fuseone_gw_control_plane_revision` | Gauge | Control plane revision the data plane serves |
| `fuseone_gw_config_reloads_total{result}` | Counter | Configuration reloads, failed ones included |

Upstream health is not a metric: see 2.5. `gateway/src/metrics.rs` lists every family.

### 2.5 Upstream Health

Each data plane runs the upstreams' health checks and reports the nodes' health to the control plane when it changes, and every 30 seconds (`ReportHealth`). The backend combines the reports of an environment's data planes, leaving out those older than 90 seconds, and serves them at `GET /api/monitoring/upstream-health` and `GET /api/apis/:id/health` (`internal/service/upstream_health.go`).

---

## 3. Architecture

```
┌─────────────────────────────────────────────────────────┐
│                   FuseOne Dashboard                      │
│                                                          │
│  ┌────────────┐  ┌─────────────┐  ┌──────────────────┐  │
│  │Traffic Feed │  │Request Detail│  │Metrics/Charts    │  │
│  │(WebSocket/  │  │(Headers,Body│  │(Latency,Errors,  │  │
│  │ SSE stream) │  │ Timing)     │  │ RPS, Bandwidth)  │  │
│  └─────┬──────┘  └──────┬──────┘  └────────┬─────────┘  │
│        │                │                   │            │
│  ┌─────┴────────────────┴───────────────────┴─────────┐  │
│  │              Go Backend API                        │  │
│  │                                                    │  │
│  │  /api/debug/logs          → query stored logs      │  │
│  │  /api/debug/logs/stream   → SSE real-time feed     │  │
│  │  /api/debug/toggle/{id}   → enable/disable debug   │  │
│  │  /api/metrics/timeseries  → metrics over time      │  │
│  │  /api/metrics/summary     → aggregated metrics     │  │
│  │  /api/metrics/top-routes  → route ranking          │  │
│  │  /api/monitoring/upstream-health → upstream health │  │
│  │                                                    │  │
│  │  /internal/debug-logs     → receive from gateway   │  │
│  └──┬──────────────┬──────────────┬───────────────────┘  │
│     │              │              │                       │
│  ┌──┴───────┐  ┌───┴──────┐  ┌───┴────────────────────┐  │
│  │PostgreSQL│  │Control   │  │fuseone-gw              │  │
│  │debug_logs│  │plane     │  │Prometheus   http-logger │  │
│  │(TTL 48h) │  │health    │  │:9091        → backend  │  │
│  └──────────┘  └──────────┘  └─────────────────────────┘  │
└─────────────────────────────────────────────────────────────┘
```

### Data Flow

1. **fuseone-gw processes a request** → `http-logger` plugin sends log entry to `POST /internal/debug-logs`
2. **Go backend receives log** → stores in PostgreSQL `debug_logs` table → pushes to SSE subscribers
3. **Frontend subscribes to SSE** → `GET /api/debug/logs/stream?route_id=X` → shows in real-time feed
4. **User clicks a log entry** → `GET /api/debug/logs/{id}` → shows full request/response detail
5. **Metrics charts** → the built-in scraper polls the `/metrics` endpoints configured in `METRICS_SCRAPE_URL`. Set each environment's `metrics_url` to its corresponding subset for attribution and health checks.
6. **Upstream health** → data planes report to the control plane → backend serves the combined view

---

## 4. Database Schema

```sql
-- migrations/000009_debug_logs.up.sql
CREATE TABLE debug_logs (
    id              BIGSERIAL PRIMARY KEY,
    route_id        TEXT NOT NULL,
    service_id      TEXT,
    consumer_name   TEXT,

    -- Request
    req_method      TEXT NOT NULL,
    req_uri         TEXT NOT NULL,
    req_headers     JSONB,
    req_body        TEXT,          -- NULL unless debug mode active
    req_size        INTEGER,
    client_ip       INET,

    -- Response
    resp_status     SMALLINT NOT NULL,
    resp_headers    JSONB,
    resp_body       TEXT,          -- NULL unless debug mode active
    resp_size       INTEGER,

    -- Timing (milliseconds)
    latency_total   INTEGER NOT NULL,
    latency_upstream INTEGER,
    latency_gateway  INTEGER,

    -- Upstream
    upstream_addr   TEXT,

    -- Timestamps
    request_time    TIMESTAMPTZ NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Indexes for common queries
CREATE INDEX idx_debug_logs_route_time ON debug_logs (route_id, request_time DESC);
CREATE INDEX idx_debug_logs_status ON debug_logs (resp_status, request_time DESC);
CREATE INDEX idx_debug_logs_created ON debug_logs (created_at);

-- Auto-cleanup: delete logs older than 48 hours
-- Run via pg_cron or application-level scheduler
-- DELETE FROM debug_logs WHERE created_at < NOW() - INTERVAL '48 hours';
```

```sql
-- migrations/000009_debug_logs.down.sql
DROP TABLE IF EXISTS debug_logs;
```

---

## 5. Gateway Configuration

The backend writes these plugin settings to the environment's gateway configuration in PostgreSQL, and the control plane streams them to the data planes. There is no gateway-side file to mount.

### 5.1 Debug Headers

fuseone-gw has no `debug.yaml`. Per-plugin timing comes from `fuseone-timing` (see 2.3).

### 5.2 Global http-logger (Lightweight -- No Bodies)

This optional configuration sends metadata without bodies. The default system flow does not install a global debug logger. Check which headers may contain sensitive data before enabling it.

```json
{
  "plugins": {
    "http-logger": {
      "uri": "http://gateway-api:8080/internal/debug-logs",
      "batch_max_size": 100,
      "buffer_duration": 5,
      "inactive_timeout": 3,
      "concat_method": "json",
      "include_req_body": false,
      "include_resp_body": false
    }
  }
}
```

### 5.3 Per-Route Debug Logger (Full Bodies)

When enabling debug, `POST /api/debug/toggle/:route_id` installs `http-logger` with `batch_max_size: 1` and the configured callback URL. The console uses `POST /api/debug/toggle-api/:api_id` to toggle the API's routes. The flags `include_req_body` and `include_resp_body` **default to true** when omitted. Without conditions, capture applies to all traffic through those routes, even without a debug header.

For metadata only, explicitly send `{"include_req_body":false,"include_resp_body":false}` when enabling debug via the API. Check the current state first because toggling an enabled route removes its logger. The following conditional logger is a separate manual configuration.

```json
{
  "plugins": {
    "http-logger": {
      "uri": "http://gateway-api:8080/internal/debug-logs",
      "batch_max_size": 1,
      "inactive_timeout": 1,
      "concat_method": "json",
      "include_req_body": true,
      "include_req_body_expr": [["http_x_fuseone_debug", "==", "true"]],
      "include_resp_body": true,
      "include_resp_body_expr": [["http_x_fuseone_debug", "==", "true"]]
    }
  }
}
```

Keep body capture off in production by default. If an incident requires it, limit access and retention, verify the effective plugin configuration and disable capture promptly.

---

## 6. Backend Implementation Plan

### 6.1 New Files

```
backend/
  internal/
    handler/
      debug_log.go        # Receive logs from the gateway, query API for frontend
    service/
      debug_log.go        # Business logic, SSE broadcast
    repository/
      debug_log.go        # PostgreSQL operations
    model/
      debug_log.go        # Data structures
  migrations/
    000009_debug_logs.up.sql
    000009_debug_logs.down.sql
```

### 6.2 API Endpoints

| Method | Path | Description |
|---|---|---|
| `POST` | `/internal/debug-logs` | Receive log batches from the gateway (internal only) |
| `GET` | `/api/debug/logs` | Query stored logs with filters |
| `GET` | `/api/debug/logs/:id` | Get single log entry with full detail |
| `GET` | `/api/debug/logs/stream` | SSE stream for real-time feed |
| `POST` | `/api/debug/toggle/:route_id` | Enable/disable debug mode on a route |
| `GET` | `/api/debug/status/:route_id` | Check if debug is enabled on a route |
| `GET` | `/api/metrics/summary` | Aggregated metrics summary |
| `GET` | `/api/metrics/timeseries` | Metrics over time |
| `GET` | `/api/metrics/top-routes` | Route ranking |
| `GET` | `/api/metrics/top-consumers` | Consumer ranking |
| `GET` | `/api/monitoring/upstream-health` | Upstream health status, from the data planes' reports |

### 6.3 SSE Implementation

```go
// Simplified SSE handler
func (h *DebugLogHandler) StreamLogs(c *gin.Context) {
    routeID := c.Query("route_id")

    c.Header("Content-Type", "text/event-stream")
    c.Header("Cache-Control", "no-cache")
    c.Header("Connection", "keep-alive")

    ch := h.service.Subscribe(routeID)
    defer h.service.Unsubscribe(ch)

    for {
        select {
        case log := <-ch:
            data, _ := json.Marshal(log)
            fmt.Fprintf(c.Writer, "data: %s\n\n", data)
            c.Writer.Flush()
        case <-c.Request.Context().Done():
            return
        }
    }
}
```

---

## 7. Frontend UI Design

### 7.1 Troubleshooting Page Layout

```
┌─────────────────────────────────────────────────────────────┐
│  API Troubleshooting                [Route: ▼ All Routes ]  │
│                                     [Status: ▼ All      ]  │
│                                     [Debug: ● ON  ○ OFF ]  │
├─────────────────────────────────────────────────────────────┤
│                                                             │
│  Live Traffic                                    [⏸ Pause] │
│  ┌─────────┬────────┬──────────────┬────────┬──────┬──────┐│
│  │ Time    │ Method │ Path         │ Status │ ms   │      ││
│  ├─────────┼────────┼──────────────┼────────┼──────┼──────┤│
│  │ 14:32:01│ GET    │ /api/users   │ 200    │ 45   │ View ││
│  │ 14:32:02│ POST   │ /api/orders  │ 500    │ 2304 │ View ││
│  │ 14:32:03│ GET    │ /api/health  │ 200    │ 3    │ View ││
│  │ 14:32:04│ PUT    │ /api/users/5 │ 403    │ 12   │ View ││
│  └─────────┴────────┴──────────────┴────────┴──────┴──────┘│
│                                                             │
│  ┌──────────────────────────────────────────────────────┐   │
│  │ Request Detail                            [⤓ cURL]  │   │
│  │                                                      │   │
│  │ [Request] [Response] [Timing] [Policies]             │   │
│  │                                                      │   │
│  │ ┌── Request Headers ──────────────────────────────┐  │   │
│  │ │ Host: api.example.com                           │  │   │
│  │ │ Authorization: Bearer eyJ...                    │  │   │
│  │ │ Content-Type: application/json                  │  │   │
│  │ └────────────────────────────────────────────────-┘  │   │
│  │                                                      │   │
│  │ ┌── Request Body (JSON) ──────────────────────────┐  │   │
│  │ │ {                                               │  │   │
│  │ │   "name": "John Doe",                          │  │   │
│  │ │   "email": "john@example.com"                  │  │   │
│  │ │ }                                               │  │   │
│  │ └────────────────────────────────────────────────-┘  │   │
│  └──────────────────────────────────────────────────────┘   │
│                                                             │
│  ┌── Timing ─────────────────────────────────────────────┐  │
│  │ |████ GW 12ms ████|████████ Upstream 33ms ████████|   │  │
│  │ Total: 45ms                                           │  │
│  └───────────────────────────────────────────────────────┘  │
│                                                             │
│  ┌── Metrics (24h) ─────────────────────────────────────┐   │
│  │ ┌──────────────┐ ┌──────────────┐ ┌──────────────┐  │   │
│  │ │ Latency      │ │ Error Rate   │ │ RPS          │  │   │
│  │ │ p50: 23ms    │ │ 4xx: 2.1%   │ │ 142 req/s    │  │   │
│  │ │ p95: 89ms    │ │ 5xx: 0.3%   │ │ peak: 312    │  │   │
│  │ │ p99: 234ms   │ │              │ │              │  │   │
│  │ │ [chart]      │ │ [chart]      │ │ [chart]      │  │   │
│  │ └──────────────┘ └──────────────┘ └──────────────┘  │   │
│  └──────────────────────────────────────────────────────┘   │
│                                                             │
│  ┌── Upstream Health ────────────────────────────────────┐  │
│  │ ● 10.0.0.5:8080  Healthy   success:142  failures:0   │  │
│  │ ○ 10.0.0.6:8080  Unhealthy success:98   failures:5   │  │
│  └───────────────────────────────────────────────────────┘  │
└─────────────────────────────────────────────────────────────┘
```

### 7.2 Frontend Components

```
frontend/src/
  app/(dashboard)/
    troubleshooting/
      page.tsx              # Main troubleshooting page
  components/
    troubleshooting/
      traffic-feed.tsx      # Live traffic table with SSE
      request-detail.tsx    # Full request/response viewer
      timing-waterfall.tsx  # Visual timing breakdown
      policy-trace.tsx      # Executed policies list
      metrics-panel.tsx     # Latency/error/RPS charts
      upstream-health.tsx   # Upstream node health
      debug-toggle.tsx      # Enable/disable debug per route
  stores/
    debug-store.ts          # Zustand store for live traffic state
```

### 7.3 Key Libraries Needed

```bash
cd frontend && pnpm add recharts       # For metrics charts
# or
cd frontend && pnpm add @tremor/react  # Alternative chart library
```

---

## 8. Performance Considerations

### Log Volume Estimation

| Traffic | Logs/hour | Storage/hour (no body) | Storage/hour (with body) |
|---|---|---|---|
| 100 req/s | 360,000 | ~180 MB | ~1.8 GB |
| 1,000 req/s | 3,600,000 | ~1.8 GB | ~18 GB |
| 10,000 req/s | 36,000,000 | ~18 GB | ~180 GB |

### Mitigation Strategies

1. **Global logger captures metadata only** (no bodies) -- ~500 bytes/log
2. **Body capture only when explicitly enabled** per route or per request
3. **48-hour TTL** with automatic cleanup via pg_cron or Go scheduler
4. **Batch insertion** -- `http-logger` sends batches (100 entries every 5 seconds)
5. **Sampling** -- For high-traffic routes, sample 10% of requests
6. **Ring buffer** -- Consider in-memory ring buffer (last 10,000 entries) for SSE feed, only persist filtered/debugged requests to PostgreSQL

### Recommended Configuration by Environment

| Environment | Global Logger | Body Capture | Retention |
|---|---|---|---|
| Development | All requests, all bodies | Always on | 24h |
| Staging | All requests, no bodies | On debug toggle | 48h |
| Production | Sampled (10%), no bodies | Off by default | 48h |
