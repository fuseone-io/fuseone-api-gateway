// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

type eventEnvFixture struct {
	ctx        context.Context
	pool       *pgxpool.Pool
	user       uuid.UUID
	src, dst   uuid.UUID
	store      *repository.GatewayConfigRepository
	repo       *repository.EventApiRepository
	deployer   *EventApiDeployer
	promotions *PromotionService
	api        *model.EventApi
}

// newEventEnvFixture has an Event API, orders, with REST produce and SSE
// and key-auth, deployed nowhere, and two environments.
func newEventEnvFixture(t *testing.T) eventEnvFixture {
	t.Helper()
	pool, _ := testdb.Pool(t)
	f := eventEnvFixture{ctx: context.Background(), pool: pool}
	if err := pool.QueryRow(f.ctx, "SELECT id FROM users LIMIT 1").Scan(&f.user); err != nil {
		t.Fatal(err)
	}
	f.src, f.dst = testdb.Env(t, pool, "source"), testdb.Env(t, pool, "target")
	reg := NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), zap.NewNop())
	f.store = repository.NewGatewayConfigRepository(pool)
	reg.SetStore(f.store)
	deps := repository.NewApiDeploymentRepository(pool)
	f.repo = repository.NewEventApiRepository(pool)
	f.deployer = NewEventApiDeployer(f.repo, deps, reg, "http://event-gateway:8090", zap.NewNop())
	defs := repository.NewApiDefinitionRepository(pool)
	f.promotions = NewPromotionService(repository.NewPromotionRequestRepository(pool), deps, defs,
		NewApiDefinitionService(defs, deps, reg, nil, zap.NewNop()), zap.NewNop())
	f.promotions.UseEventApis(f.deployer)

	var conn uuid.UUID
	if err := pool.QueryRow(f.ctx, `INSERT INTO kafka_connections (name, brokers) VALUES ('k', '{k:9092}') RETURNING id`).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	f.api = &model.EventApi{Name: "Orders", Slug: "orders", KafkaConnectionID: conn, TopicName: "orders",
		RestProduce: true, SSEEnabled: true, ContextPath: "/events", Plugins: json.RawMessage(`{"key-auth":{}}`),
		ConsumerGroupPrefix: "fuseone-eg", AutoOffsetReset: "latest", Status: "draft"}
	if err := f.repo.Create(f.ctx, f.api); err != nil {
		t.Fatal(err)
	}
	return f
}

// routes are the Event API's routes in env, by URI, with their plugins.
func (f eventEnvFixture) routes(t *testing.T, env uuid.UUID) map[string]string {
	t.Helper()
	all, err := f.store.List(f.ctx, env, "routes")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, raw := range all {
		var r struct {
			URI     string                     `json:"uri"`
			Labels  map[string]string          `json:"labels"`
			Plugins map[string]json.RawMessage `json:"plugins"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatal(err)
		}
		if r.Labels["_fuseone_event_api"] != f.api.ID.String() {
			continue
		}
		var names []string
		for name := range r.Plugins {
			if name != "proxy-rewrite" {
				names = append(names, name)
			}
		}
		got[r.URI] = strings.Join(names, ",")
	}
	return got
}

func (f eventEnvFixture) status(t *testing.T) string {
	t.Helper()
	ea, err := f.repo.GetByID(f.ctx, f.api.ID)
	if err != nil || ea == nil {
		t.Fatalf("event api %v (%v)", ea, err)
	}
	return ea.Status
}

// setPlugins saves the Event API with other plugins, as the console does.
func (f eventEnvFixture) setPlugins(t *testing.T, plugins string) {
	t.Helper()
	f.api.Plugins = json.RawMessage(plugins)
	if err := f.repo.Update(f.ctx, f.api); err != nil {
		t.Fatal(err)
	}
}

func (f eventEnvFixture) deploy(t *testing.T, env uuid.UUID) *model.EventApiDeployment {
	t.Helper()
	d, err := f.deployer.Deploy(f.ctx, f.api.ID, env, &f.user)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

const produceURI, streamURI = "/events/orders/produce", "/events/orders/stream"

// Each environment has its own routes and deployment: deploying in one, or
// removing it there, leaves the other as it is. The Event API is active
// while it is deployed somewhere.
func TestEventAPIDeploysPerEnvironment(t *testing.T) {
	f := newEventEnvFixture(t)
	first := f.deploy(t, f.src)
	f.setPlugins(t, `{"key-auth":{},"cors":{}}`)
	second := f.deploy(t, f.dst)
	if first.EnvironmentID != f.src || second.EnvironmentID != f.dst || first.DeployedBy == nil || *first.DeployedBy != f.user {
		t.Fatalf("deployments %+v %+v", first, second)
	}
	if got := f.routes(t, f.src); len(got) != 2 || got[produceURI] != "key-auth" || got[streamURI] != "key-auth" {
		t.Fatalf("source routes %v", got)
	}
	if got := f.routes(t, f.dst); len(got) != 2 || !strings.Contains(got[produceURI], "cors") {
		t.Fatalf("target routes %v", got)
	}
	if f.status(t) != "active" {
		t.Fatalf("status %s", f.status(t))
	}

	// A redeploy replaces the environment's routes alone.
	again := f.deploy(t, f.src)
	if got := f.routes(t, f.src); len(got) != 2 || !strings.Contains(got[produceURI], "cors") {
		t.Fatalf("source routes after a redeploy %v", got)
	}
	if string(again.RouteIDs) == string(first.RouteIDs) {
		t.Fatalf("the redeploy kept the routes %s", again.RouteIDs)
	}
	list, err := f.repo.ListDeployments(f.ctx, f.api.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("deployments %+v (%v)", list, err)
	}

	if err := f.deployer.Undeploy(f.ctx, f.api.ID, f.src); err != nil {
		t.Fatal(err)
	}
	if got := f.routes(t, f.src); len(got) != 0 {
		t.Fatalf("source routes after its removal %v", got)
	}
	if got := f.routes(t, f.dst); len(got) != 2 {
		t.Fatalf("target routes after the source's removal %v", got)
	}
	if f.status(t) != "active" {
		t.Fatalf("deployed to the target: %s", f.status(t))
	}
	if err := f.deployer.Undeploy(f.ctx, f.api.ID, f.dst); err != nil {
		t.Fatal(err)
	}
	if f.status(t) != "draft" {
		t.Fatalf("deployed nowhere: %s", f.status(t))
	}
	// Removing what is not deployed changes nothing.
	if err := f.deployer.Undeploy(f.ctx, f.api.ID, f.dst); err != nil {
		t.Fatal(err)
	}
}

// Without an environment, the default one.
func TestEventAPIDeploysToTheDefaultEnvironment(t *testing.T) {
	f := newEventEnvFixture(t)
	var def uuid.UUID
	if err := f.pool.QueryRow(f.ctx, `SELECT id FROM environments WHERE is_default`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	if d := f.deploy(t, uuid.Nil); d.EnvironmentID != def {
		t.Fatalf("deployed to %s, want the default %s", d.EnvironmentID, def)
	}
	if got := f.routes(t, def); len(got) != 2 {
		t.Fatalf("default routes %v", got)
	}
}

// Deleting an Event API removes its routes in every environment.
func TestEventAPIDeleteRemovesItsRoutesEverywhere(t *testing.T) {
	f := newEventEnvFixture(t)
	f.deploy(t, f.src)
	f.deploy(t, f.dst)
	if err := f.deployer.Delete(f.ctx, f.api.ID); err != nil {
		t.Fatal(err)
	}
	if len(f.routes(t, f.src)) != 0 || len(f.routes(t, f.dst)) != 0 {
		t.Fatalf("routes left: %v %v", f.routes(t, f.src), f.routes(t, f.dst))
	}
	if ea, err := f.repo.GetByID(f.ctx, f.api.ID); err != nil || ea != nil {
		t.Fatalf("event api %v (%v)", ea, err)
	}
	if err := f.deployer.Delete(f.ctx, f.api.ID); !errors.Is(err, ErrEventApiNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

// The routes map the slug to the Event Gateway's topic: it does not change
// while they are in place.
func TestEventAPISlugIsKeptWhileDeployed(t *testing.T) {
	f := newEventEnvFixture(t)
	f.deploy(t, f.src)
	f.api.Slug = "orders-v2"
	if err := f.repo.Update(f.ctx, f.api); !errors.Is(err, repository.ErrEventApiSlugDeployed) {
		t.Fatalf("slug change while deployed: %v", err)
	}
	if err := f.deployer.Undeploy(f.ctx, f.api.ID, f.src); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.Update(f.ctx, f.api); err != nil {
		t.Fatalf("slug change once undeployed: %v", err)
	}
}

func (f eventEnvFixture) promote(t *testing.T) *model.PromotionRequest {
	t.Helper()
	p, err := f.promotions.Create(f.ctx, &model.CreatePromotionRequest{EventApiID: &f.api.ID, SourceEnvID: f.src, TargetEnvID: f.dst}, f.user)
	if err != nil {
		t.Fatal(err)
	}
	if p.EventApiID == nil || *p.EventApiID != f.api.ID || p.ApiDefinitionID != uuid.Nil {
		t.Fatalf("promotion of %v / %v", p.EventApiID, p.ApiDefinitionID)
	}
	if _, err := f.promotions.Review(f.ctx, p.ID, "approve", f.user, "ok"); err != nil {
		t.Fatal(err)
	}
	return p
}

// A promotion deploys the source's deployment to the target, as it was
// approved; a rollback gives the target back what it had.
func TestEventAPIPromotion(t *testing.T) {
	f := newEventEnvFixture(t)
	f.deploy(t, f.src)
	first := f.promote(t)
	// An edit after the request stays out of the promotion.
	f.setPlugins(t, `{"key-auth":{},"cors":{}}`)
	done, err := f.promotions.Execute(f.ctx, first.ID, f.user)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != model.PromotionDeployed || done.TargetPrevious == nil || *done.TargetPrevious != model.TargetPreviousNone {
		t.Fatalf("executed %+v", done)
	}
	if got := f.routes(t, f.dst); len(got) != 2 || got[produceURI] != "key-auth" {
		t.Fatalf("target routes %v", got)
	}
	d, err := f.repo.GetDeployment(f.ctx, f.api.ID, f.dst)
	if err != nil || d == nil || d.PromotionRequestID == nil || *d.PromotionRequestID != first.ID {
		t.Fatalf("target deployment %+v (%v)", d, err)
	}
	if _, err := f.promotions.Rollback(f.ctx, first.ID, f.user); !errors.Is(err, ErrRollbackUnavailable) {
		t.Fatalf("rollback of a first deployment: %v", err)
	}

	// The source moves on, and so does the target; the rollback brings
	// the target back to the first promotion's routes.
	f.deploy(t, f.src)
	second := f.promote(t)
	if second.DiffSummary == nil || !strings.Contains(string(second.DiffSummary), "cors") {
		t.Fatalf("diff %s", second.DiffSummary)
	}
	if _, err := f.promotions.Execute(f.ctx, second.ID, f.user); err != nil {
		t.Fatal(err)
	}
	if got := f.routes(t, f.dst); !strings.Contains(got[produceURI], "cors") {
		t.Fatalf("target routes after the second promotion %v", got)
	}
	back, err := f.promotions.Rollback(f.ctx, second.ID, f.user)
	if err != nil {
		t.Fatal(err)
	}
	if back.Status != model.PromotionRolledBack {
		t.Fatalf("rolled back %+v", back)
	}
	if got := f.routes(t, f.dst); len(got) != 2 || got[produceURI] != "key-auth" {
		t.Fatalf("target routes after the rollback %v", got)
	}
	if d, _ := f.repo.GetDeployment(f.ctx, f.api.ID, f.dst); d == nil || d.PromotionRequestID == nil || *d.PromotionRequestID != first.ID {
		t.Fatalf("target deployment after the rollback %+v", d)
	}
}

// A promotion is of its subject's slug: one requested before the slug
// changed is refused.
func TestEventAPIPromotionRefusesAnotherSlug(t *testing.T) {
	f := newEventEnvFixture(t)
	f.deploy(t, f.src)
	p := f.promote(t)
	if err := f.deployer.Undeploy(f.ctx, f.api.ID, f.src); err != nil {
		t.Fatal(err)
	}
	f.api.Slug = "orders-v2"
	if err := f.repo.Update(f.ctx, f.api); err != nil {
		t.Fatal(err)
	}
	if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); !errors.Is(err, ErrEventApiSnapshotSlug) {
		t.Fatalf("execute: %v", err)
	}
	if len(f.routes(t, f.dst)) != 0 {
		t.Fatalf("target routes %v", f.routes(t, f.dst))
	}
}

// A promotion is of an API or of an Event API.
func TestPromotionNamesOneSubject(t *testing.T) {
	f := newEventEnvFixture(t)
	for name, req := range map[string]*model.CreatePromotionRequest{
		"none": {SourceEnvID: f.src, TargetEnvID: f.dst},
		"both": {ApiDefinitionID: uuid.New(), EventApiID: &f.api.ID, SourceEnvID: f.src, TargetEnvID: f.dst},
		"same": {EventApiID: &f.api.ID, SourceEnvID: f.src, TargetEnvID: f.src},
	} {
		if _, err := f.promotions.Create(f.ctx, req, f.user); !errors.Is(err, ErrInvalidPromotion) {
			t.Errorf("%s: %v", name, err)
		}
	}
	missing := uuid.New()
	if _, err := f.promotions.Create(f.ctx, &model.CreatePromotionRequest{EventApiID: &missing, SourceEnvID: f.src, TargetEnvID: f.dst}, f.user); !errors.Is(err, ErrEventApiNotFound) {
		t.Errorf("unknown Event API: %v", err)
	}
}
