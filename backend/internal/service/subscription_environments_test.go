// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// consumerAdmin is an Admin API holding consumers.
type consumerAdmin struct {
	mu        sync.Mutex
	consumers map[string]map[string]any
}

func (a *consumerAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	name, ok := strings.CutPrefix(r.URL.Path, "/apisix/admin/consumers/")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodGet:
		c, found := a.consumers[name]
		if !found {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error_msg":"Key not found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"key": "/apisix/consumers/" + name, "value": c})
	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		var c map[string]any
		_ = json.Unmarshal(body, &c)
		a.consumers[name] = c
		_, _ = w.Write([]byte(`{"key":"/apisix/consumers/` + name + `","value":` + string(body) + `}`))
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (a *consumerAdmin) group(name string) any {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c, ok := a.consumers[name]; ok {
		return c["group_id"]
	}
	return "<no consumer>"
}

type subSetup struct {
	pool               *pgxpool.Pool
	subs               *repository.SubscriptionRepository
	deploys            *repository.ApiDeploymentRepository
	def, staging, prod uuid.UUID
	defAdmin, stg, prd *consumerAdmin
	svc                *SubscriptionService
}

// newSubSetup: three environments (the first the default), each behind an
// Admin API holding the consumer "alice".
func newSubSetup(t *testing.T) *subSetup {
	t.Helper()
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	if _, err := pool.Exec(ctx, `UPDATE environments SET is_default = false`); err != nil {
		t.Fatal(err)
	}
	s := &subSetup{pool: pool, subs: repository.NewSubscriptionRepository(pool), deploys: repository.NewApiDeploymentRepository(pool)}
	s.def = testdb.Env(t, pool, "sub-default")
	s.staging = testdb.Env(t, pool, "sub-staging")
	s.prod = testdb.Env(t, pool, "sub-prod")
	if _, err := pool.Exec(ctx, `UPDATE environments SET is_default = true WHERE id = $1`, s.def); err != nil {
		t.Fatal(err)
	}
	clients := adminClients{}
	for env, admin := range map[uuid.UUID]**consumerAdmin{s.def: &s.defAdmin, s.staging: &s.stg, s.prod: &s.prd} {
		*admin = &consumerAdmin{consumers: map[string]map[string]any{"alice": {"username": "alice"}}}
		srv := httptest.NewServer(*admin)
		t.Cleanup(srv.Close)
		clients[env] = NewAPISIXClient(&config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop())
	}
	s.svc = NewSubscriptionService(s.subs, s.deploys, repository.NewEnvironmentRepository(pool), clients, zap.NewNop())
	return s
}

func (s *subSetup) api(t *testing.T, deployedTo ...uuid.UUID) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	var id uuid.UUID
	if err := s.pool.QueryRow(ctx, `INSERT INTO api_definitions (name, definition) VALUES ($1, '{}') RETURNING id`,
		"api-"+uuid.NewString()[:8]).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for _, env := range deployedTo {
		if _, err := s.deploys.Upsert(ctx, id, env, "svc", []string{"r"}, json.RawMessage(`{}`), nil); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func (s *subSetup) approve(t *testing.T, api uuid.UUID, plan string) *model.Subscription {
	t.Helper()
	ctx := context.Background()
	var user uuid.UUID
	if err := s.pool.QueryRow(ctx, `SELECT id FROM users LIMIT 1`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	sub, err := s.svc.Create(ctx, &model.CreateSubscriptionRequest{ConsumerUsername: "alice", ApiDefinitionID: api, PlanID: plan}, user)
	if err != nil {
		t.Fatal(err)
	}
	if sub, err = s.svc.Approve(ctx, sub.ID, user); err != nil {
		t.Fatal(err)
	}
	return sub
}

// An approval gives the consumer its plan where the API is deployed, and
// only there.
func TestApprovalGroupsTheConsumerWhereTheAPIIsDeployed(t *testing.T) {
	s := newSubSetup(t)
	s.approve(t, s.api(t, s.staging, s.prod), "gold")
	if g := s.stg.group("alice"); g != "gold" {
		t.Errorf("staging group_id %v, want gold", g)
	}
	if g := s.prd.group("alice"); g != "gold" {
		t.Errorf("prod group_id %v, want gold", g)
	}
	if g := s.defAdmin.group("alice"); g != nil {
		t.Errorf("default environment group_id %v: the API is not deployed there", g)
	}
}

// An API deployed nowhere yet keeps today's behaviour: the default
// environment.
func TestApprovalOfAnUndeployedAPIGroupsInTheDefaultEnvironment(t *testing.T) {
	s := newSubSetup(t)
	s.approve(t, s.api(t), "gold")
	if g := s.defAdmin.group("alice"); g != "gold" {
		t.Errorf("default group_id %v, want gold", g)
	}
}

// An environment without the consumer is left alone; the others still get
// the plan.
func TestApprovalSkipsAnEnvironmentWithoutTheConsumer(t *testing.T) {
	s := newSubSetup(t)
	delete(s.stg.consumers, "alice")
	s.approve(t, s.api(t, s.staging, s.prod), "gold")
	if g := s.prd.group("alice"); g != "gold" {
		t.Errorf("prod group_id %v, want gold", g)
	}
	if _, ok := s.stg.consumers["alice"]; ok {
		t.Error("a consumer was created in staging")
	}
}

// A revocation takes the plan away only where no other active subscription
// of the consumer to that plan still needs it.
func TestRevocationKeepsThePlanWhereAnotherSubscriptionNeedsIt(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	both := s.approve(t, s.api(t, s.staging, s.prod), "gold")
	s.approve(t, s.api(t, s.prod), "gold") // prod still needs gold
	if _, err := s.svc.Revoke(ctx, both.ID, ""); err != nil {
		t.Fatal(err)
	}
	if g := s.stg.group("alice"); g != nil {
		t.Errorf("staging group_id %v: nothing there needs gold any more", g)
	}
	if g := s.prd.group("alice"); g != "gold" {
		t.Errorf("prod group_id %v: the other subscription needs gold", g)
	}
}

// A revocation does not take away a group the consumer has from another
// plan.
func TestRevocationLeavesAnotherPlansGroup(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	sub := s.approve(t, s.api(t, s.staging), "gold")
	s.stg.consumers["alice"]["group_id"] = "silver" // changed since
	if _, err := s.svc.Revoke(ctx, sub.ID, ""); err != nil {
		t.Fatal(err)
	}
	if g := s.stg.group("alice"); g != "silver" {
		t.Errorf("staging group_id %v, want silver", g)
	}
}

// The consumer is written back as it is, not inside the Admin API's
// {"key", "value"} envelope a read returns.
func TestApprovalWritesTheConsumerNotItsEnvelope(t *testing.T) {
	s := newSubSetup(t)
	s.stg.consumers["alice"]["plugins"] = map[string]any{"key-auth": map[string]any{"key": "k"}}
	s.approve(t, s.api(t, s.staging), "gold")
	c := s.stg.consumers["alice"]
	if _, wrapped := c["value"]; wrapped {
		t.Fatalf("consumer written inside its envelope: %v", c)
	}
	if c["username"] != "alice" || c["plugins"] == nil || c["group_id"] != "gold" {
		t.Errorf("consumer %v", c)
	}
}

func (s *subSetup) suspend(t *testing.T, sub *model.Subscription) {
	t.Helper()
	if _, err := s.svc.Suspend(context.Background(), sub.ID); err != nil {
		t.Fatal(err)
	}
}

// A suspension takes the plan away where nothing else needs it.
func TestSuspensionReleasesThePlanWhereNoLongerNeeded(t *testing.T) {
	s := newSubSetup(t)
	sub := s.approve(t, s.api(t, s.staging, s.prod), "gold")
	s.suspend(t, sub)
	if g := s.stg.group("alice"); g != nil {
		t.Errorf("staging group_id %v after suspension", g)
	}
	if g := s.prd.group("alice"); g != nil {
		t.Errorf("prod group_id %v after suspension", g)
	}
}

// A suspension keeps a plan another active subscription gives.
func TestSuspensionKeepsASharedPlan(t *testing.T) {
	s := newSubSetup(t)
	sub := s.approve(t, s.api(t, s.staging, s.prod), "gold")
	s.approve(t, s.api(t, s.prod), "gold")
	s.suspend(t, sub)
	if g := s.stg.group("alice"); g != nil {
		t.Errorf("staging group_id %v after suspension", g)
	}
	if g := s.prd.group("alice"); g != "gold" {
		t.Errorf("prod group_id %v: the other subscription needs gold", g)
	}
}

// A suspension leaves a group from another plan.
func TestSuspensionLeavesAnotherPlansGroup(t *testing.T) {
	s := newSubSetup(t)
	sub := s.approve(t, s.api(t, s.staging), "gold")
	s.stg.consumers["alice"]["group_id"] = "silver"
	s.suspend(t, sub)
	if g := s.stg.group("alice"); g != "silver" {
		t.Errorf("staging group_id %v, want silver", g)
	}
}

// A reactivation gives the plan back where the API is deployed.
func TestReactivationReappliesThePlan(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	sub := s.approve(t, s.api(t, s.staging), "gold")
	s.suspend(t, sub)
	got, err := s.svc.Reactivate(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.SubscriptionActive {
		t.Errorf("status %s, want active", got.Status)
	}
	if g := s.stg.group("alice"); g != "gold" {
		t.Errorf("staging group_id %v, want gold", g)
	}
	if g := s.defAdmin.group("alice"); g != nil {
		t.Errorf("default group_id %v: the API is not deployed there", g)
	}
}

// Only a suspended subscription is reactivated.
func TestARevokedSubscriptionCannotBeReactivated(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	sub := s.approve(t, s.api(t, s.staging), "gold")
	if _, err := s.svc.Revoke(ctx, sub.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.Reactivate(ctx, sub.ID); err == nil {
		t.Fatal("a revoked subscription was reactivated")
	}
	if g := s.stg.group("alice"); g != nil {
		t.Errorf("staging group_id %v", g)
	}
	if _, err := s.svc.Reactivate(ctx, s.approve(t, s.api(t, s.prod), "gold").ID); err == nil {
		t.Fatal("an active subscription was reactivated")
	}
}

// A plan given in the default environment before the first deploy is
// taken away there too, once the API is deployed elsewhere.
func TestRevocationReleasesAGrantMadeBeforeTheFirstDeploy(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	api := s.api(t)
	sub := s.approve(t, api, "gold")
	if g := s.defAdmin.group("alice"); g != "gold" {
		t.Fatalf("default group_id %v, want gold", g)
	}
	if _, err := s.deploys.Upsert(ctx, api, s.prod, "svc", []string{"r"}, json.RawMessage(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.Revoke(ctx, sub.ID, ""); err != nil {
		t.Fatal(err)
	}
	if g := s.defAdmin.group("alice"); g != nil {
		t.Errorf("default group_id %v: the grant was left behind", g)
	}
}

// Revoking a suspended subscription releases nothing twice, and nothing
// another subscription has been given since.
func TestRevokingASuspendedSubscriptionIsIdempotent(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	api := s.api(t, s.staging)
	sub := s.approve(t, api, "gold")
	s.suspend(t, sub)
	s.approve(t, s.api(t, s.staging), "gold") // gives gold in staging again
	if _, err := s.svc.Revoke(ctx, sub.ID, ""); err != nil {
		t.Fatal(err)
	}
	if g := s.stg.group("alice"); g != "gold" {
		t.Errorf("staging group_id %v: the active subscription needs gold", g)
	}
}
