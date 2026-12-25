// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
	"go.uber.org/zap"
)

// The runtime fallback during an outage should not replace the stored
// backend when the user edits only the other half of the settings.
func TestTheUntouchedBackendKeepsItsStoredConfigAfterAnOutage(t *testing.T) {
	ctx := context.Background()
	for _, legacy := range []bool{true, false} {
		name := "split"
		if legacy {
			name = "legacy"
		}
		t.Run(name, func(t *testing.T) {
			h, repo, r, user := credentialsHandler(t)
			var ready atomic.Bool
			es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("X-Elastic-Product", "Elasticsearch")
				w.Header().Set("Content-Type", "application/json")
				if !ready.Load() {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				u, p, _ := req.BasicAuth()
				if u != "demo" || p != "test-value" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Write([]byte(`{"acknowledged":true}`))
			}))
			defer es.Close()
			stored := &BackendConfig{Type: "elasticsearch", Elasticsearch: &ESSettingsPayload{Addresses: []string{es.URL}, Username: "demo", Password: "test-value"}}
			cfg := AnalyticsBackendSettings{Type: stored.Type, Elasticsearch: stored.Elasticsearch}
			if !legacy {
				sealed, err := sealConfig(h.sealer, stored)
				if err != nil {
					t.Fatal(err)
				}
				cfg = AnalyticsBackendSettings{TraceBackend: sealed, MetricsBackend: &BackendConfig{Type: "postgresql"}}
			}
			raw, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.Upsert(ctx, "analytics_backend", raw, user); err != nil {
				t.Fatal(err)
			}
			h.InitFromSettings(ctx)
			if h.proxy.CurrentTraceType() != repository.BackendPostgreSQL {
				t.Fatal("expected fallback on initial ES failure")
			}
			ready.Store(true)
			// A restart at this point recovers the configured backend.
			control := NewAnalyticsBackendHandler(repository.NewAnalyticsProxy(nil, zap.NewNop()), repo, nil, zap.NewNop())
			control.SetSealer(sealing.New("test-only"))
			control.InitFromSettings(ctx)
			if control.proxy.CurrentTraceType() != repository.BackendElasticsearch {
				t.Fatal("control restart did not recover Elasticsearch")
			}
			prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
			}))
			defer prom.Close()
			req := BackendConfig{Type: "prometheus", Prometheus: &PrometheusSettingsPayload{URL: prom.URL}}
			w := credentialsRequest(t, r, "POST", "/settings/metrics-backend/switch", req)
			if w.Code != 200 {
				t.Fatalf("metrics switch: %d", w.Code)
			}
			saved, err := repo.Get(ctx, "analytics_backend")
			if err != nil {
				t.Fatal(err)
			}
			var got AnalyticsBackendSettings
			if err := json.Unmarshal(saved, &got); err != nil {
				t.Fatal(err)
			}
			if got.TraceBackend == nil || got.TraceBackend.Type != "elasticsearch" {
				t.Error("saving only metrics overwrote the stored trace backend")
			}
			after := NewAnalyticsBackendHandler(repository.NewAnalyticsProxy(nil, zap.NewNop()), repo, nil, zap.NewNop())
			after.SetSealer(sealing.New("test-only"))
			after.InitFromSettings(ctx)
			if after.proxy.CurrentMetricsType() != repository.BackendPrometheus {
				t.Fatal("new metrics config was not saved")
			}
			if after.proxy.CurrentTraceType() != repository.BackendElasticsearch {
				t.Errorf("traces after restart with Elasticsearch healthy: %s", after.proxy.CurrentTraceType())
			}
		})
	}
}
