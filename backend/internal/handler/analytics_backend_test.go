// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// gwRoutes names routes by ID and tells the fuseone-gw engine.
type gwRoutes struct{}

func (gwRoutes) ReverseLookup(id string) string       { return id }
func (gwRoutes) GatewayEngine(context.Context) string { return "fuseone-gw" }

// A Prometheus backend chosen in the console is the one the gateway-api
// starts with after a restart: its connection is kept, and it reads the
// families of the environment's engine.
func TestPrometheusBackendSurvivesARestart(t *testing.T) {
	pool, _ := testdb.Pool(t)
	var user uuid.UUID
	if err := pool.QueryRow(context.Background(), `SELECT id FROM users LIMIT 1`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var queries []string
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.Query().Get("query"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	defer prom.Close()
	settings := repository.NewSettingsRepository(pool)
	audit := middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop())

	before := handlerWith(pool, settings, audit)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user) })
	r.PUT("/metrics-backend", before.SwitchMetricsBackend)
	w := httptest.NewRecorder()
	body := `{"type":"prometheus","prometheus":{"url":"` + prom.URL + `"}}`
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/metrics-backend", bytes.NewBufferString(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("switch: %d %s", w.Code, w.Body)
	}

	// the restart: a new proxy and handler from the stored settings
	proxy := repository.NewAnalyticsProxy(pool, zap.NewNop())
	after := NewAnalyticsBackendHandler(proxy, settings, audit, zap.NewNop())
	after.SetRouteResolver(gwRoutes{})
	after.InitFromSettings(context.Background())
	if got := proxy.CurrentMetricsType(); got != repository.BackendPrometheus {
		t.Fatalf("metrics backend after restart: %s", got)
	}
	mu.Lock()
	queries = nil
	mu.Unlock()
	if _, err := proxy.Summary(context.Background(), repository.MetricsFilter{RangeStr: "1h"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	all := strings.Join(queries, "\n")
	if !strings.Contains(all, "fuseone_gw_http_status_total") || strings.Contains(all, "apisix_http_status") {
		t.Fatalf("queries after restart:\n%s", all)
	}
}

func handlerWith(pool *pgxpool.Pool, settings *repository.SettingsRepository, audit *middleware.AuditLogger) *AnalyticsBackendHandler {
	h := NewAnalyticsBackendHandler(repository.NewAnalyticsProxy(pool, zap.NewNop()), settings, audit, zap.NewNop())
	h.SetRouteResolver(gwRoutes{})
	return h
}
