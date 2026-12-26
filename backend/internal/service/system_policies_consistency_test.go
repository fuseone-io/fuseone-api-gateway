// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// Exercise the background OnSaved call and a tracing update on the same
// SystemPolicies instance. The recording Admin API protects its own state.
func TestPolicyReviewConcurrentSaveAndTracing(t *testing.T) {
	s := newPolicySetup(t)
	s.sp.SetEnvironments(policyEnvs{s.apisix}, s.sp.clients)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := make(chan struct{})
	done := make(chan error, 2)
	go func() {
		<-start
		for range 8 {
			if err := s.sp.EnsureIn(ctx, s.apisix); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	go func() {
		<-start
		for i := range 8 {
			if err := s.sp.UpdateTracing(ctx, i%2 == 0, float64(i+1)/10, 7); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	close(start)
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

// Hold an older save after it picked the plugins, before the actual store
// transaction. A serialized implementation may defer the newer operation.
type delayedPolicyBatch struct {
	FlowBatcher
	delayed         atomic.Bool
	started, resume chan struct{}
}

func (d *delayedPolicyBatch) Batch(ctx context.Context, env uuid.UUID, plan func(repository.BatchReader) ([]repository.Write, error)) (int64, error) {
	if d.delayed.CompareAndSwap(false, true) {
		close(d.started)
		select {
		case <-d.resume:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return d.FlowBatcher.Batch(ctx, env, plan)
}

func TestPolicyReviewLateSaveCannotReenableTracing(t *testing.T) {
	s := newPolicySetup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	s.sp.SetEnvironments(policyEnvs{s.gw}, s.sp.clients)
	// Install the metadata first, as in an existing tracing-enabled gateway.
	if err := s.sp.EnsureIn(ctx, s.gw); err != nil {
		t.Fatal(err)
	}
	d := &delayedPolicyBatch{FlowBatcher: s.store, started: make(chan struct{}), resume: make(chan struct{})}
	s.sp.SetFlowStore(d, nil)
	saved := make(chan error, 1)
	go func() { saved <- s.sp.EnsureIn(ctx, s.gw) }()
	select {
	case <-d.started:
	case <-ctx.Done():
		t.Fatal("save did not reach the store")
	}
	updated := make(chan error, 1)
	go func() { updated <- s.sp.UpdateTracing(ctx, false, 1, 7) }()
	select {
	case err := <-updated:
		if err != nil {
			t.Error(err)
		}
		updated = nil
	case <-time.After(500 * time.Millisecond):
	}
	close(d.resume)
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	if updated != nil {
		if err := <-updated; err != nil {
			t.Fatal(err)
		}
	}
	var flow struct {
		Plugins map[string]any `json:"plugins"`
	}
	if err := json.Unmarshal(s.store.bucket(s.gw.ID, "platform_flows")[SystemFlowID], &flow); err != nil {
		t.Fatal(err)
	}
	if flow.Plugins["opentelemetry"] != nil || flow.Plugins["fuseone-timing"] != nil {
		t.Fatal("the older environment save restored tracing after it was disabled")
	}
}

func TestPolicyReviewEmptyEnvironmentListUsesFallback(t *testing.T) {
	s := newPolicySetup(t)
	s.sp.SetEnvironments(policyEnvs{}, s.sp.clients)
	if err := s.sp.EnsureSystemGlobalRules(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !s.fallback.wrote("global_rules/"+SystemGlobalRuleID) || !s.fallback.wrote("plugin_metadata/opentelemetry") {
		t.Fatalf("no environments configured: %d fallback PUTs", s.fallback.count())
	}
}

// Another API replica saves the engine change and invalidates its own
// registry. The next tracing change runs on the replica with a warm cache.
func TestPolicyReviewEngineChangeOnAnotherReplica(t *testing.T) {
	for _, engine := range []string{EngineFuseoneGW, EngineAPISIX} {
		t.Run(engine, func(t *testing.T) {
			ctx := context.Background()
			pool, _ := testdb.Pool(t)
			envs := repository.NewEnvironmentRepository(pool)
			store := repository.NewGatewayConfigRepository(pool)
			admin := &policyAdmin{}
			server := httptest.NewServer(admin)
			defer server.Close()
			previous := EngineAPISIX
			if engine == EngineAPISIX {
				previous = EngineFuseoneGW
			}
			env := model.Environment{Name: "edge", Slug: "edge", AdminURL: server.URL, Engine: previous}
			if err := envs.Create(ctx, &env); err != nil {
				t.Fatal(err)
			}
			registry := NewAPISIXClientRegistry(envs, &config.APISIXConfig{}, zap.NewNop())
			registry.SetRecorder(store)
			if _, err := registry.GetClient(ctx, env.ID); err != nil {
				t.Fatal(err)
			}
			env.Engine = engine
			if err := envs.Update(ctx, &env); err != nil {
				t.Fatal(err)
			}
			fresh, err := envs.GetByID(ctx, env.ID)
			if err != nil || fresh == nil || fresh.Engine != engine {
				t.Fatalf("engine update: %v", err)
			}
			sp := NewSystemPolicies(registry.Fallback(), &config.TracingConfig{}, zap.NewNop())
			sp.SetFlowStore(store, nil)
			sp.SetEnvironments(policyEnvs{*fresh}, registry)
			if err := sp.UpdateTracing(ctx, true, 0.2, 7); err != nil {
				t.Fatal(err)
			}
			if engine == EngineAPISIX {
				if !admin.wrote("global_rules/"+SystemGlobalRuleID) || !admin.wrote("plugin_metadata/opentelemetry") {
					t.Fatalf("after switch to APISIX: %d PUTs to the new engine", admin.count())
				}
				return
			}
			if admin.count() != 0 {
				t.Errorf("sent %d PUTs to the former APISIX after switch to gateway", admin.count())
			}
			raw, found, err := store.Get(ctx, env.ID, "plugin_metadata", "opentelemetry")
			var meta struct {
				Collector map[string]any `json:"collector"`
			}
			if err != nil || !found || json.Unmarshal(raw, &meta) != nil || meta.Collector == nil {
				t.Errorf("gateway metadata has no collector: found=%v err=%v", found, err)
			}
		})
	}
}

// tracingSetting is a TracingStore holding the persisted "tracing" setting.
type tracingSetting string

func (s tracingSetting) Get(_ context.Context, key string) (json.RawMessage, error) {
	if key != "tracing" || s == "" {
		return nil, nil
	}
	return json.RawMessage(s), nil
}

// At start, the setting saved from the console wins over the config file.
func TestSystemPoliciesStartWithThePersistedTracing(t *testing.T) {
	s := newPolicySetup(t)
	s.sp.SetTracingStore(tracingSetting(`{"enabled":false,"sample_rate":1,"retention_days":7}`))
	if err := s.sp.EnsureSystemGlobalRules(context.Background()); err != nil {
		t.Fatal(err)
	}
	var flow struct {
		Plugins map[string]any `json:"plugins"`
	}
	if err := json.Unmarshal(s.store.bucket(s.gw.ID, "platform_flows")[SystemFlowID], &flow); err != nil {
		t.Fatal(err)
	}
	if flow.Plugins["request-id"] == nil || flow.Plugins["opentelemetry"] != nil {
		t.Errorf("system flow plugins with tracing saved off: %v", flow.Plugins)
	}
	if s.admin.wrote("plugin_metadata/opentelemetry") {
		t.Error("tracing metadata written with tracing saved off")
	}
	if s.sp.Current().Enabled {
		t.Error("the instance's memory did not follow the persisted setting")
	}
}

type failingEnvs struct{ policyEnvs }

func (failingEnvs) List(context.Context) ([]model.Environment, error) {
	return nil, context.DeadlineExceeded
}

// Not knowing the environments, the fallback client is not written: it may
// be the wrong target.
func TestSystemPoliciesUnlistedEnvironmentsWriteNothing(t *testing.T) {
	s := newPolicySetup(t)
	s.sp.SetEnvironments(failingEnvs{}, s.sp.clients)
	_ = s.sp.EnsureSystemGlobalRules(context.Background())
	if n := s.fallback.count() + s.admin.count(); n != 0 {
		t.Errorf("%d writes with the environments unknown", n)
	}
}

// An Admin API moved on another replica: the client cached for the old
// address is not used.
func TestRegistryClientForFollowsAnAddressChange(t *testing.T) {
	old, moved := &policyAdmin{}, &policyAdmin{}
	oldSrv, movedSrv := httptest.NewServer(old), httptest.NewServer(moved)
	defer oldSrv.Close()
	defer movedSrv.Close()
	registry := NewAPISIXClientRegistry(nil, &config.APISIXConfig{}, zap.NewNop())
	env := model.Environment{ID: uuid.New(), Slug: "edge", Engine: EngineAPISIX, AdminURL: oldSrv.URL}
	first, err := registry.ClientFor(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := registry.ClientFor(context.Background(), env); again != first {
		t.Error("an unchanged environment got a new client")
	}
	env.AdminURL = movedSrv.URL
	sp := NewSystemPolicies(registry.Fallback(), &config.TracingConfig{}, zap.NewNop())
	sp.SetEnvironments(policyEnvs{env}, registry)
	if err := sp.EnsureIn(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if old.count() != 0 || !moved.wrote("global_rules/"+SystemGlobalRuleID) {
		t.Errorf("writes: old address %d, new address %d", old.count(), moved.count())
	}
}
