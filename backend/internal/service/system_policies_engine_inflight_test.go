// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// The former APISIX receives the rule before the switch, but replies only
// after another replica has installed the gateway's system flow. The
// recorder must not put the legacy rule back into the active gateway.
func TestPolicyReviewInFlightOldEngineCannotRestoreGlobalRule(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	envs := repository.NewEnvironmentRepository(pool)
	store := repository.NewGatewayConfigRepository(pool)
	started, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	resources := make(map[string]json.RawMessage)
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if r.Method == http.MethodPut {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			resources[path] = raw
			mu.Unlock()
			if path == "/apisix/admin/global_rules/"+SystemGlobalRuleID {
				once.Do(func() {
					close(started)
					select {
					case <-resume:
					case <-ctx.Done():
					}
				})
			}
		}
		mu.Lock()
		value := resources[path]
		mu.Unlock()
		if value == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"key": path, "value": value})
	}))
	defer admin.Close()
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	env := model.Environment{Name: "Switch", Slug: "switch", AdminURL: admin.URL, Engine: EngineAPISIX}
	if err := envs.Create(ctx, &env); err != nil {
		t.Fatal(err)
	}
	replica := func() *SystemPolicies {
		registry := NewAPISIXClientRegistry(envs, &config.APISIXConfig{}, zap.NewNop())
		registry.SetRecorder(store)
		sp := NewSystemPolicies(registry.Fallback(), &config.TracingConfig{Enabled: true, SampleRate: 1}, zap.NewNop())
		sp.SetFlowStore(store, nil)
		sp.SetEnvironments(envs, registry)
		sp.SetTracingStore(repository.NewSettingsRepository(pool))
		return sp
	}
	first, second := replica(), replica()
	oldResult := make(chan error, 1)
	go func(old model.Environment) { oldResult <- first.EnsureIn(ctx, old) }(env)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("old APISIX did not receive the initial write")
	}
	switched := make(chan error, 1)
	go func(now model.Environment) {
		now.Engine = EngineFuseoneGW
		if err := envs.Update(ctx, &now); err != nil {
			switched <- err
			return
		}
		if _, err := ConvertGlobalRules(ctx, store, now.ID); err != nil {
			switched <- err
			return
		}
		switched <- second.EnsureIn(ctx, now)
	}(env)
	// A fix may serialize the switch with the outstanding operation.
	select {
	case err := <-switched:
		if err != nil {
			t.Fatal(err)
		}
		switched = nil
	case <-time.After(time.Second):
	}
	unblock()
	if err := <-oldResult; err != nil {
		t.Logf("superseded publication: %v", err)
	}
	if switched != nil {
		if err := <-switched; err != nil {
			t.Fatal(err)
		}
	}
	if _, found, err := store.Get(ctx, env.ID, "platform_flows", SystemFlowID); err != nil || !found {
		t.Fatalf("missing gateway flow: %v", err)
	}
	if _, found, err := store.Get(ctx, env.ID, "global_rules", SystemGlobalRuleID); err != nil || found {
		t.Fatalf("gateway has both the system flow and the old APISIX rule: found=%v err=%v", found, err)
	}
}
