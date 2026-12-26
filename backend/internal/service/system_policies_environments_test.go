// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
)

// policyAdmin is an APISIX Admin API recording the PUTs it is sent.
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

type policySetup struct {
	gw, apisix model.Environment
	store      *memStore
	admin      *policyAdmin
	fallback   *policyAdmin
	sp         *SystemPolicies
}

// newPolicySetup: an environment on the FuseOne Gateway, one on APISIX, and
// the fallback client the policies were written through before.
func newPolicySetup(t *testing.T) *policySetup {
	t.Helper()
	s := &policySetup{
		gw:       model.Environment{ID: uuid.New(), Slug: "gw", Engine: EngineFuseoneGW},
		apisix:   model.Environment{ID: uuid.New(), Slug: "apisix", Engine: EngineAPISIX},
		admin:    &policyAdmin{},
		fallback: &policyAdmin{},
	}
	s.store = newMemStore(s.gw.ID)
	srv := httptest.NewServer(s.admin)
	t.Cleanup(srv.Close)
	fallback := httptest.NewServer(s.fallback)
	t.Cleanup(fallback.Close)
	clients := adminClients{
		s.gw.ID:     NewStoreAdminClient(s.store, s.gw.ID, nil, zap.NewNop()),
		s.apisix.ID: NewAPISIXClient(&config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop()),
	}
	s.sp = NewSystemPolicies(NewAPISIXClient(&config.APISIXConfig{AdminURL: fallback.URL}, zap.NewNop()),
		&config.TracingConfig{Enabled: true, SampleRate: 1}, zap.NewNop())
	s.sp.SetFlowStore(s.store, nil)
	s.sp.SetEnvironments(policyEnvs{s.gw, s.apisix}, clients)
	return s
}

func (s *policySetup) gwHasPolicies(t *testing.T) {
	t.Helper()
	if s.store.bucket(s.gw.ID, "platform_flows")[SystemFlowID] == nil {
		t.Error("no system flow on the FuseOne Gateway environment")
	}
	var meta map[string]any
	if err := json.Unmarshal(s.store.bucket(s.gw.ID, "plugin_metadata")["opentelemetry"], &meta); err != nil || meta["collector"] == nil {
		t.Errorf("opentelemetry metadata on the FuseOne Gateway environment: %v %v", meta, err)
	}
}

// Every environment gets the platform's policies, each through its own
// client; the fallback client is not written.
func TestSystemPoliciesReachEveryEnvironment(t *testing.T) {
	s := newPolicySetup(t)
	if err := s.sp.EnsureSystemGlobalRules(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.gwHasPolicies(t)
	if !s.admin.wrote("global_rules/"+SystemGlobalRuleID) || !s.admin.wrote("plugin_metadata/opentelemetry") {
		t.Errorf("APISIX environment writes: %v", s.admin.puts)
	}
	if n := s.fallback.count(); n != 0 {
		t.Errorf("%d writes through the fallback client: %v", n, s.fallback.puts)
	}
}

// An environment that cannot be written does not keep the others from
// their policies.
func TestSystemPoliciesFailureInOneEnvironmentLeavesTheOthers(t *testing.T) {
	s := newPolicySetup(t)
	s.admin.status = http.StatusServiceUnavailable
	_ = s.sp.EnsureSystemGlobalRules(context.Background())
	s.gwHasPolicies(t)
}

// A tracing change reaches every environment.
func TestSystemPoliciesTracingChangeReachesEveryEnvironment(t *testing.T) {
	s := newPolicySetup(t)
	if err := s.sp.UpdateTracing(context.Background(), false, 1, 0); err != nil {
		t.Fatal(err)
	}
	var flow struct {
		Plugins map[string]any `json:"plugins"`
	}
	if err := json.Unmarshal(s.store.bucket(s.gw.ID, "platform_flows")[SystemFlowID], &flow); err != nil {
		t.Fatal(err)
	}
	if flow.Plugins["opentelemetry"] != nil || flow.Plugins["request-id"] == nil {
		t.Errorf("FuseOne Gateway flow with tracing off: %v", flow.Plugins)
	}
	if !s.admin.wrote("global_rules/" + SystemGlobalRuleID) {
		t.Errorf("APISIX environment writes: %v", s.admin.puts)
	}
}

// One environment, created or changed, gets its policies alone.
func TestSystemPoliciesEnsureInOneEnvironment(t *testing.T) {
	s := newPolicySetup(t)
	if err := s.sp.EnsureIn(context.Background(), s.gw); err != nil {
		t.Fatal(err)
	}
	s.gwHasPolicies(t)
	if n := s.admin.count(); n != 0 {
		t.Errorf("the APISIX environment was written: %v", s.admin.puts)
	}
}
