// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/fuseone/api-gateway/internal/sealing"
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
	var queries, passwords []string
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.Query().Get("query"))
		_, pass, _ := r.BasicAuth()
		passwords = append(passwords, pass)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	defer prom.Close()
	settings := repository.NewSettingsRepository(pool)
	audit := middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop())

	sealer := sealing.New("test-key")
	before := handlerWith(pool, settings, audit)
	before.SetSealer(sealer)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user) })
	r.PUT("/metrics-backend", before.SwitchMetricsBackend)
	switchTo := func(password string) {
		t.Helper()
		w := httptest.NewRecorder()
		body := `{"type":"prometheus","prometheus":{"url":"` + prom.URL + `","username":"u","password":"` + password + `"}}`
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/metrics-backend", bytes.NewBufferString(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("switch: %d %s", w.Code, w.Body)
		}
	}
	switchTo("s3cret")
	// the same connection again, its password left empty: the stored one stays
	switchTo("")
	raw, _ := settings.Get(context.Background(), "analytics_backend")
	if strings.Contains(string(raw), "s3cret") || !strings.Contains(string(raw), sealing.Prefix) {
		t.Fatalf("stored: %s", raw)
	}

	// the restart: a new proxy and handler from the stored settings
	proxy := repository.NewAnalyticsProxy(pool, zap.NewNop())
	after := NewAnalyticsBackendHandler(proxy, settings, audit, zap.NewNop())
	after.SetRouteResolver(gwRoutes{})
	after.SetSealer(sealer)
	after.InitFromSettings(context.Background())
	if got := proxy.CurrentMetricsType(); got != repository.BackendPrometheus {
		t.Fatalf("metrics backend after restart: %s", got)
	}
	mu.Lock()
	queries, passwords = nil, nil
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
	for _, p := range passwords {
		if p != "s3cret" {
			t.Fatalf("Prometheus asked with password %q after restart", p)
		}
	}
}

// Without GATEWAY_CONFIG_KEY a credential is not stored: it would be kept
// in the clear.
func TestAnalyticsCredentialsNeedTheSealingKey(t *testing.T) {
	pool, _ := testdb.Pool(t)
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	defer prom.Close()
	settings := repository.NewSettingsRepository(pool)
	h := handlerWith(pool, settings, middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop()))
	r := gin.New()
	r.PUT("/metrics-backend", h.SwitchMetricsBackend)
	w := httptest.NewRecorder()
	body := `{"type":"prometheus","prometheus":{"url":"` + prom.URL + `","password":"s3cret"}}`
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/metrics-backend", bytes.NewBufferString(body)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("answered %d %s", w.Code, w.Body)
	}
	if raw, _ := settings.Get(context.Background(), "analytics_backend"); raw != nil {
		t.Fatalf("stored: %s", raw)
	}
}

// Settings are read with settings:read (viewers too): their credentials
// are never answered, only whether they are set.
func TestSettingsAnswerNoCredentials(t *testing.T) {
	pool, _ := testdb.Pool(t)
	var user uuid.UUID
	if err := pool.QueryRow(context.Background(), `SELECT id FROM users LIMIT 1`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	settings := repository.NewSettingsRepository(pool)
	stored := `{"metrics_backend":{"type":"prometheus","prometheus":{"url":"http://p","username":"u","password":"s3cret"}},` +
		`"trace_backend":{"type":"elasticsearch","elasticsearch":{"addresses":["http://e"],"password":"","api_key":"k3y"}}}`
	if err := settings.Upsert(context.Background(), "analytics_backend", json.RawMessage(stored), user); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.GET("/settings/:key", NewSettingsHandler(settings, nil).Get)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/settings/analytics_backend", nil))
	var resp struct {
		Data struct {
			Metrics struct {
				Prometheus map[string]any `json:"prometheus"`
			} `json:"metrics_backend"`
			Trace struct {
				Elasticsearch map[string]any `json:"elasticsearch"`
			} `json:"trace_backend"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(w.Body.String(), "s3cret") || strings.Contains(w.Body.String(), "k3y") {
		t.Fatalf("answered %s", w.Body)
	}
	p, e := resp.Data.Metrics.Prometheus, resp.Data.Trace.Elasticsearch
	if p["url"] != "http://p" || p["password_set"] != true || e["api_key_set"] != true || e["password_set"] != false {
		t.Fatalf("answered %s", w.Body)
	}
}

func handlerWith(pool *pgxpool.Pool, settings *repository.SettingsRepository, audit *middleware.AuditLogger) *AnalyticsBackendHandler {
	h := NewAnalyticsBackendHandler(repository.NewAnalyticsProxy(pool, zap.NewNop()), settings, audit, zap.NewNop())
	h.SetRouteResolver(gwRoutes{})
	return h
}
