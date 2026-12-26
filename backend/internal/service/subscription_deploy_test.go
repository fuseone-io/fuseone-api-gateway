// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

func (s *subSetup) deploy(t *testing.T, api, env uuid.UUID) {
	t.Helper()
	if _, err := s.deploys.Upsert(context.Background(), api, env, "svc", []string{"r"}, json.RawMessage(`{}`), nil); err != nil {
		t.Fatal(err)
	}
}

// Deploying an API to one more environment gives its active subscribers
// their plan there, at once.
func TestDeployGivesTheSubscribersTheirPlan(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	api := s.api(t, s.staging)
	s.approve(t, api, "gold")
	s.deploy(t, api, s.prod)
	if err := s.svc.ProvisionAPI(ctx, api); err != nil {
		t.Fatal(err)
	}
	if g := s.prd.group("alice"); g != "gold" {
		t.Errorf("prod group after the deploy = %v, want gold", g)
	}
}

// The deployment marks the consumers' groups in its own transaction: a
// provisioning cut short is left to the retry worker.
func TestDeployLeavesThePlanToTheWorker(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	api := s.api(t, s.staging)
	s.approve(t, api, "gold")
	s.deploy(t, api, s.prod)
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if g := s.prd.group("alice"); g != "gold" {
		t.Errorf("prod group after the worker = %v, want gold", g)
	}
}

// An API deployed nowhere gave its plan in the default environment; its
// first deployment moves the plan there.
func TestFirstDeployMovesThePlanFromTheDefaultEnvironment(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	api := s.api(t)
	s.approve(t, api, "gold")
	if g := s.defAdmin.group("alice"); g != "gold" {
		t.Fatalf("default group before the deploy = %v", g)
	}
	s.deploy(t, api, s.staging)
	if err := s.svc.ProvisionAPI(ctx, api); err != nil {
		t.Fatal(err)
	}
	if g := s.stg.group("alice"); g != "gold" {
		t.Errorf("staging group = %v, want gold", g)
	}
	if g := s.defAdmin.group("alice"); g != nil {
		t.Errorf("default group after the API left it = %v, want none", g)
	}
}

// Removing a deployment takes the plan away there.
func TestUndeployTakesThePlanAway(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	api := s.api(t, s.staging, s.prod)
	s.approve(t, api, "gold")
	if err := s.deploys.DeleteByAPIAndEnv(ctx, api, s.prod); err != nil {
		t.Fatal(err)
	}
	if err := s.svc.ProvisionAPI(ctx, api); err != nil {
		t.Fatal(err)
	}
	if g := s.prd.group("alice"); g != nil {
		t.Errorf("prod group after the undeploy = %v, want none", g)
	}
	if g := s.stg.group("alice"); g != "gold" {
		t.Errorf("staging group = %v, want gold", g)
	}
}

// A redeploy to an environment the API already is in calls for nothing.
func TestRedeployMarksNothing(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	api := s.api(t, s.staging)
	s.approve(t, api, "gold")
	s.deploy(t, api, s.staging)
	pending, err := s.subs.PendingGrants(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Errorf("pending after a redeploy: %v", pending)
	}
}

// Deleting an environment, or an API, with deployments and subscribers
// still works: the marks the cascade makes do not break it.
func TestCascadingDeletesWithSubscribers(t *testing.T) {
	ctx := context.Background()
	s := newSubSetup(t)
	api := s.api(t, s.staging, s.prod)
	s.approve(t, api, "gold")
	if _, err := s.pool.Exec(ctx, `DELETE FROM environments WHERE id = $1`, s.prod); err != nil {
		t.Fatalf("delete an environment the API is deployed to: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM api_definitions WHERE id = $1`, api); err != nil {
		t.Fatalf("delete the API: %v", err)
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if g := s.stg.group("alice"); g != nil {
		t.Errorf("staging group after the API was deleted = %v, want none", g)
	}
}

// A deploy hands the API on once it is recorded (the subscribers' plans
// follow, see ProvisionAPI); a failed one does not.
func TestDeployHandsTheAPIOn(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	admin := permissiveAdmin(t)
	if _, err := pool.Exec(ctx, `UPDATE environments SET admin_url = $1 WHERE is_default`, admin.URL); err != nil {
		t.Fatal(err)
	}
	registry := NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool),
		&config.APISIXConfig{AdminURL: "http://127.0.0.1:1"}, zap.NewNop())
	defs := repository.NewApiDefinitionRepository(pool)
	svc := NewApiDefinitionService(defs, repository.NewApiDeploymentRepository(pool), registry, nil, zap.NewNop())
	var deployed []uuid.UUID
	svc.OnDeployed(func(_ context.Context, api uuid.UUID) { deployed = append(deployed, api) })
	def := &model.ApiDefinition{
		Name: "orders", SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"orders","context_path":"/orders",
			"endpoint":{"nodes":{"backend:80":1}},
			"flows":[{"id":"f1","name":"list","entrypoint":{"path":"/list","methods":["GET"]},"policies":[]}]}`),
	}
	if err := defs.Create(ctx, def); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Deploy(ctx, def.ID, uuid.Nil, nil); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if len(deployed) != 1 || deployed[0] != def.ID {
		t.Errorf("handed on after the deploy: %v", deployed)
	}
	if _, err := svc.Deploy(ctx, uuid.New(), uuid.Nil, nil); err == nil {
		t.Fatal("deploy of an unknown API succeeded")
	}
	if len(deployed) != 1 {
		t.Errorf("a failed deploy was handed on: %v", deployed)
	}
}
