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

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
	"go.uber.org/zap"
)

func TestLegacySplitPreservesTracing(t *testing.T) {
	h, repo, r, user := credentialsHandler(t)
	const marker = "legacy-test-value"
	es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		w.Header().Set("Content-Type", "application/json")
		u, p, _ := req.BasicAuth()
		if u != "demo" || p != marker {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"acknowledged":true}`))
	}))
	defer es.Close()
	ctx := context.Background()
	raw, err := json.Marshal(AnalyticsBackendSettings{Type: "elasticsearch", Elasticsearch: &ESSettingsPayload{Addresses: []string{es.URL}, Username: "demo", Password: marker}})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Upsert(ctx, "analytics_backend", raw, user); err != nil {
		t.Fatal(err)
	}
	h.InitFromSettings(ctx)
	if h.proxy.CurrentTraceType() != repository.BackendElasticsearch || h.proxy.CurrentMetricsType() != repository.BackendElasticsearch {
		t.Fatal("legacy fixture failed to start")
	}
	w := credentialsRequest(t, r, "POST", "/settings/metrics-backend/switch", BackendConfig{Type: "postgresql"})
	if w.Code != 200 {
		t.Fatalf("switch: %d", w.Code)
	}
	if h.proxy.CurrentTraceType() != repository.BackendElasticsearch {
		t.Fatal("trace changed at switch")
	}
	saved, err := repo.Get(ctx, "analytics_backend")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(saved, []byte(marker)) {
		t.Error("stored plaintext still present after saving with sealing configured")
	}
	after := NewAnalyticsBackendHandler(repository.NewAnalyticsProxy(nil, zap.NewNop()), repo, nil, zap.NewNop())
	after.SetSealer(sealing.New("test-only"))
	after.InitFromSettings(ctx)
	if after.proxy.CurrentTraceType() != repository.BackendElasticsearch {
		t.Errorf("after switching only metrics, trace backend changed on restart from Elasticsearch to %s", after.proxy.CurrentTraceType())
	}
}

func TestElasticChangeAuthMode(t *testing.T) {
	h, _, _, _ := credentialsHandler(t)
	endpoint := []string{"http://es.invalid"}
	old := &BackendConfig{Type: "elasticsearch", Elasticsearch: &ESSettingsPayload{Addresses: endpoint, APIKey: "test-only-key"}}
	_, stored, err := h.prepare(old, nil)
	if err != nil {
		t.Fatal(err)
	}
	next := &BackendConfig{Type: "elasticsearch", Elasticsearch: &ESSettingsPayload{Addresses: endpoint, Username: "new-user", Password: "new-test-password"}}
	plain, _, err := h.prepare(next, stored)
	if err != nil {
		t.Fatal(err)
	}
	if plain.Elasticsearch.APIKey != "" {
		t.Error("the previous API key still has priority over the newly supplied username and password")
	}
}
