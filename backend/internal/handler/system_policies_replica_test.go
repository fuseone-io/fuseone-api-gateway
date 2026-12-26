// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// Both replicas start with tracing enabled. One disables it through HTTP.
// A subsequent edit of the environment on the other replica must not
// recreate an enabled system flow from its local startup configuration.
func TestPolicyReviewSavedOnAnotherReplicaKeepsPersistedTracing(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	if _, err := pool.Exec(ctx, "UPDATE environments SET engine='fuseone-gw'"); err != nil {
		t.Fatal(err)
	}
	var user uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	envs := repository.NewEnvironmentRepository(pool)
	env, err := envs.GetDefault(ctx)
	if err != nil || env == nil {
		t.Fatalf("default environment: %v", err)
	}
	settings := repository.NewSettingsRepository(pool)
	store := repository.NewGatewayConfigRepository(pool)
	log := zap.NewNop()
	replica := func() (*service.SystemPolicies, *service.APISIXClientRegistry, *config.TracingConfig) {
		registry := service.NewAPISIXClientRegistry(envs, &config.APISIXConfig{}, log)
		registry.SetRecorder(store)
		cfg := &config.TracingConfig{Enabled: true, SampleRate: 1, RetentionDays: 7}
		sp := service.NewSystemPolicies(registry.Fallback(), cfg, log)
		sp.SetFlowStore(store, nil)
		sp.SetEnvironments(envs, registry)
		// as main wires it: the persisted tracing setting is the one in force
		sp.SetTracingStore(settings)
		return sp, registry, cfg
	}
	first, _, cfg := replica()
	second, registry, _ := replica()
	tracing := NewTraceHandler(nil, nil, cfg, first, settings, nil, log)
	edit := NewEnvironmentHandler(envs, middleware.NewAuditLogger(repository.NewAuditRepository(pool), log), log)
	edit.SetRegistry(registry)
	var saved bool
	edit.OnSaved(func(ctx context.Context, env model.Environment) {
		saved = true
		// Complete the callback synchronously to check the resulting flow.
		if err := second.EnsureIn(ctx, env); err != nil {
			t.Error(err)
		}
	})
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user); c.Next() })
	router.PUT("/tracing/settings", tracing.UpdateTracingSettings)
	router.PUT("/environments/:id", edit.Update)
	put := func(path, body string) {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("PUT %s: %d", path, w.Code)
		}
	}
	checkDisabled := func(stage string) {
		t.Helper()
		raw, err := settings.Get(ctx, "tracing")
		var persisted struct {
			Enabled *bool `json:"enabled"`
		}
		if err != nil || json.Unmarshal(raw, &persisted) != nil || persisted.Enabled == nil || *persisted.Enabled {
			t.Fatalf("disabled setting missing: %v", err)
		}
		flow, found, err := store.Get(ctx, env.ID, "platform_flows", service.SystemFlowID)
		var policy struct {
			Plugins map[string]any `json:"plugins"`
		}
		if err != nil || !found || json.Unmarshal(flow, &policy) != nil || policy.Plugins["request-id"] == nil {
			t.Fatalf("missing system flow: %v", err)
		}
		if policy.Plugins["opentelemetry"] != nil || policy.Plugins["fuseone-timing"] != nil {
			t.Fatalf("%s: tracing enabled in the system flow while the persisted setting is disabled", stage)
		}
	}
	put("/tracing/settings", `{"enabled":false}`)
	checkDisabled("after settings update")
	put("/environments/"+env.ID.String(), `{"description":"renamed by another replica"}`)
	if !saved {
		t.Fatal("environment callback did not run")
	}
	checkDisabled("after edit on second replica")
}
