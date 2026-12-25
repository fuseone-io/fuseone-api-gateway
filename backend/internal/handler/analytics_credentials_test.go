// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

func credentialsHandler(t *testing.T) (*AnalyticsBackendHandler, *repository.SettingsRepository, *gin.Engine, uuid.UUID) {
	t.Helper()
	pool, _ := testdb.Pool(t)
	var user uuid.UUID
	if err := pool.QueryRow(context.Background(), "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	repo := repository.NewSettingsRepository(pool)
	audit := middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop())
	h := handlerWith(pool, repo, audit)
	h.SetSealer(sealing.New("test-only"))
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user) })
	sh := NewSettingsHandler(repo, audit)
	r.PUT("/settings/:key", sh.Update)
	r.GET("/settings/:key", sh.Get)
	r.POST("/settings/metrics-backend/switch", h.SwitchMetricsBackend)
	r.POST("/settings/prometheus/test", h.TestPrometheus)
	return h, repo, r, user
}

func credentialsRequest(t *testing.T, r *gin.Engine, method, path string, data any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

func TestGenericSettingsWrite(t *testing.T) {
	_, repo, r, _ := credentialsHandler(t)
	const marker = "synthetic-settings-field"
	payload := AnalyticsBackendSettings{MetricsBackend: &BackendConfig{Type: "prometheus", Prometheus: &PrometheusSettingsPayload{URL: "http://metrics.invalid", Username: "demo", Password: marker}}}
	w := credentialsRequest(t, r, "PUT", "/settings/analytics_backend", gin.H{"value": payload})
	raw, err := repo.Get(context.Background(), "analytics_backend")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(marker)) {
		t.Errorf("plaintext copied to database through generic update, status %d", w.Code)
	}
	if bytes.Contains(w.Body.Bytes(), []byte(marker)) {
		t.Errorf("generic response includes unredacted field, status %d", w.Code)
	}
}

func TestTestConnectionWithSavedPassword(t *testing.T) {
	_, _, r, _ := credentialsHandler(t)
	const marker = "test-only-value"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		u, p, _ := req.BasicAuth()
		if u != "demo" || p != marker {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	defer srv.Close()
	p := &PrometheusSettingsPayload{URL: srv.URL, Username: "demo", Password: marker}
	for _, pass := range []string{marker, ""} {
		p.Password = pass
		w := credentialsRequest(t, r, "POST", "/settings/metrics-backend/switch", BackendConfig{Type: "prometheus", Prometheus: p})
		if w.Code != 200 {
			t.Fatalf("save returned %d", w.Code)
		}
	}
	w := credentialsRequest(t, r, "POST", "/settings/prometheus/test", p)
	var result struct {
		Data struct {
			OK      bool   `json:"ok"`
			Message string `json:"message"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !result.Data.OK {
		t.Errorf("same connection was saved and re-saved successfully but its test failed: %s", result.Data.Message)
	}
}
