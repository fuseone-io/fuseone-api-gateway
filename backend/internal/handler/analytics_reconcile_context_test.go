// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/repository"
)

// A listener must be able to stop while a candidate accepts a connection
// but stalls before replying. Exercise the ping and the template request.
func TestAReconciliationStopsWhileElasticsearchHangs(t *testing.T) {
	for _, stage := range []string{"ping", "template"} {
		t.Run(stage, func(t *testing.T) {
			h, repo, _, user := credentialsHandler(t)
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once sync.Once
			es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Elastic-Product", "Elasticsearch")
				if stage == "template" && r.Method == http.MethodHead {
					w.WriteHeader(http.StatusOK)
					return
				}
				once.Do(func() { close(started) })
				select {
				case <-r.Context().Done():
				case <-release:
				}
				w.WriteHeader(http.StatusBadRequest)
			}))
			defer es.Close()
			cfg := AnalyticsBackendSettings{TraceBackend: &BackendConfig{Type: "elasticsearch", Elasticsearch: &ESSettingsPayload{Addresses: []string{es.URL}}}}
			raw, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.Upsert(context.Background(), "analytics_backend", raw, user); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			go func() { defer close(done); h.Reconcile(ctx) }()
			defer func() { cancel(); close(release); <-done }()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("candidate not contacted")
			}
			cancel()
			select {
			case <-done:
			case <-time.After(750 * time.Millisecond):
				t.Fatal("reconcile still holds the handler after cancellation until the remote server replies")
			}
			if h.proxy.CurrentTraceType() != repository.BackendPostgreSQL {
				t.Fatal("a cancelled candidate became active")
			}
		})
	}
}
