// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// Use a connection that can read the settings, but cannot commit changes.
func TestAFailedWriteIsNotASwitch(t *testing.T) {
	ctx := context.Background()
	pool, dsn := testdb.Pool(t)
	var user uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	ro, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	repo := repository.NewSettingsRepository(ro)
	h := handlerWith(pool, repo, middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop()))
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user) })
	r.POST("/settings/metrics-backend/switch", h.SwitchMetricsBackend)
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	defer prom.Close()
	w := credentialsRequest(t, r, "POST", "/settings/metrics-backend/switch", BackendConfig{Type: "prometheus", Prometheus: &PrometheusSettingsPayload{URL: prom.URL}})
	saved, err := repo.Get(ctx, "analytics_backend")
	if err != nil {
		t.Fatal(err)
	}
	if saved != nil {
		t.Fatal("read-only test setup did not reject the write")
	}
	if w.Code >= 200 && w.Code < 300 {
		t.Errorf("reported HTTP %d even though settings were not persisted; in-memory metrics backend: %s", w.Code, h.proxy.CurrentMetricsType())
	}
}
