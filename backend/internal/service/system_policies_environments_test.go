// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testadmin"
)

// policyAdmin is an Admin API recording the PUTs it is sent: the fallback
// client's, for the policies written without environments.
type policyAdmin struct {
	mu     sync.Mutex
	puts   []string
	status int
}

func (a *policyAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Method == http.MethodPut {
		a.puts = append(a.puts, strings.TrimPrefix(r.URL.Path, "/apisix/admin/"))
	}
	if a.status != 0 {
		w.WriteHeader(a.status)
		return
	}
	_, _ = w.Write([]byte(`{"key":"/apisix/x","value":{}}`))
}

func (a *policyAdmin) wrote(path string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range a.puts {
		if p == path {
			return true
		}
	}
	return false
}

func (a *policyAdmin) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.puts)
}

type policyEnvs []model.Environment

func (e policyEnvs) List(context.Context) ([]model.Environment, error) { return e, nil }

func (e policyEnvs) GetByID(_ context.Context, id uuid.UUID) (*model.Environment, error) {
	for _, env := range e {
		if env.ID == id {
			return &env, nil
		}
	}
	return nil, nil
}

func (c adminClients) ClientFor(_ context.Context, env model.Environment) (*APISIXClient, error) {
	return c[env.ID], nil
}

// failingFlows is the flow store, refusing the environments in fail.
type failingFlows struct {
	FlowBatcher
	mu   sync.Mutex
	fail map[uuid.UUID]bool
}

func (f *failingFlows) Batch(ctx context.Context, env uuid.UUID, plan func(repository.BatchReader) ([]repository.Write, error)) (int64, error) {
	f.mu.Lock()
	fail := f.fail[env]
	f.mu.Unlock()
	if fail {
		return 0, errors.New("store unavailable")
	}
	return f.FlowBatcher.Batch(ctx, env, plan)
}

type policySetup struct {
	gw, edge model.Environment
	store    *memStore
	flows    *failingFlows
	fallback *policyAdmin
	sp       *SystemPolicies
}

// newPolicySetup: two environments on one store, and the fallback client
// the policies are written through when no environment is known.
func newPolicySetup(t *testing.T) *policySetup {
	t.Helper()
	s := &policySetup{
		gw:       model.Environment{ID: uuid.New(), Slug: "gw", Engine: EngineFuseoneGW},
		edge:     model.Environment{ID: uuid.New(), Slug: "edge", Engine: EngineFuseoneGW},
		fallback: &policyAdmin{},
	}
	s.store = newMemStore(s.gw.ID, s.edge.ID)
	s.flows = &failingFlows{FlowBatcher: s.store, fail: map[uuid.UUID]bool{}}
	fallback := httptest.NewServer(s.fallback)
	t.Cleanup(fallback.Close)
	clients := adminClients{
		s.gw.ID:   NewStoreAdminClient(s.store, s.gw.ID, nil, zap.NewNop()),
		s.edge.ID: NewStoreAdminClient(s.store, s.edge.ID, nil, zap.NewNop()),
	}
	s.sp = NewSystemPolicies(NewAPISIXClientWith(testadmin.Transport(fallback.URL, ""), zap.NewNop()),
		&config.TracingConfig{Enabled: true, SampleRate: 1}, zap.NewNop())
	s.sp.SetFlowStore(s.flows, nil)
	s.sp.SetEnvironments(policyEnvs{s.gw, s.edge}, clients)
	return s
}

// hasPolicies checks env has the system flow and the tracing metadata.
func (s *policySetup) hasPolicies(t *testing.T, env model.Environment) {
	t.Helper()
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if s.store.bucket(env.ID, "platform_flows")[SystemFlowID] == nil {
		t.Errorf("no system flow on %s", env.Slug)
	}
	var meta map[string]any
	if err := json.Unmarshal(s.store.bucket(env.ID, "plugin_metadata")["opentelemetry"], &meta); err != nil || meta["collector"] == nil {
		t.Errorf("opentelemetry metadata on %s: %v %v", env.Slug, meta, err)
	}
}

// written is how many policies env holds: its flows and plugin metadata.
func (s *policySetup) written(env model.Environment) int {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	return len(s.store.bucket(env.ID, "platform_flows")) + len(s.store.bucket(env.ID, "plugin_metadata"))
}

// systemFlow is the plugins of env's system flow.
func (s *policySetup) systemFlow(t *testing.T, env model.Environment) map[string]any {
	t.Helper()
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	var flow struct {
		Plugins map[string]any `json:"plugins"`
	}
	if err := json.Unmarshal(s.store.bucket(env.ID, "platform_flows")[SystemFlowID], &flow); err != nil {
		t.Fatal(err)
	}
	return flow.Plugins
}

// Every environment gets the platform's policies, each through its own
// client; the fallback client is not written.
func TestSystemPoliciesReachEveryEnvironment(t *testing.T) {
	s := newPolicySetup(t)
	if err := s.sp.EnsureSystemGlobalRules(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.hasPolicies(t, s.gw)
	s.hasPolicies(t, s.edge)
	if n := s.fallback.count(); n != 0 {
		t.Errorf("%d writes through the fallback client: %v", n, s.fallback.puts)
	}
}

// An environment that cannot be written does not keep the others from
// their policies.
func TestSystemPoliciesFailureInOneEnvironmentLeavesTheOthers(t *testing.T) {
	s := newPolicySetup(t)
	s.flows.fail[s.edge.ID] = true
	_ = s.sp.EnsureSystemGlobalRules(context.Background())
	s.hasPolicies(t, s.gw)
}

// A tracing change reaches every environment.
func TestSystemPoliciesTracingChangeReachesEveryEnvironment(t *testing.T) {
	s := newPolicySetup(t)
	if err := s.sp.UpdateTracing(context.Background(), false, 1, 0); err != nil {
		t.Fatal(err)
	}
	for _, env := range []model.Environment{s.gw, s.edge} {
		if p := s.systemFlow(t, env); p["opentelemetry"] != nil || p["request-id"] == nil {
			t.Errorf("%s flow with tracing off: %v", env.Slug, p)
		}
	}
}

// One environment, created or changed, gets its policies alone.
func TestSystemPoliciesEnsureInOneEnvironment(t *testing.T) {
	s := newPolicySetup(t)
	if err := s.sp.EnsureIn(context.Background(), s.gw); err != nil {
		t.Fatal(err)
	}
	s.hasPolicies(t, s.gw)
	if n := s.written(s.edge); n != 0 {
		t.Errorf("the other environment was written: %d policies", n)
	}
}
