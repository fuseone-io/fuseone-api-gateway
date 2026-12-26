// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

type promotionFixture struct {
	ctx        context.Context
	pool       *pgxpool.Pool
	user       uuid.UUID
	src, dst   uuid.UUID
	store      *repository.GatewayConfigRepository
	defs       *repository.ApiDefinitionRepository
	deps       *repository.ApiDeploymentRepository
	apis       *ApiDefinitionService
	promotions *PromotionService
	api        *model.ApiDefinition
}

// newPromotionFixture deploys an API on the source, with one flow and the
// node approved:80, and has its promotion to the target approved.
func newPromotionFixture(t *testing.T) (promotionFixture, *model.PromotionRequest) {
	t.Helper()
	pool, _ := testdb.Pool(t)
	f := promotionFixture{ctx: context.Background(), pool: pool}
	if err := pool.QueryRow(f.ctx, "SELECT id FROM users LIMIT 1").Scan(&f.user); err != nil {
		t.Fatal(err)
	}
	f.src, f.dst = testdb.Env(t, pool, "source"), testdb.Env(t, pool, "target")
	reg := NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), zap.NewNop())
	f.store = repository.NewGatewayConfigRepository(pool)
	reg.SetStore(f.store)
	f.defs = repository.NewApiDefinitionRepository(pool)
	f.deps = repository.NewApiDeploymentRepository(pool)
	f.apis = NewApiDefinitionService(f.defs, f.deps, reg, nil, zap.NewNop())
	f.promotions = NewPromotionService(repository.NewPromotionRequestRepository(pool), f.deps, f.defs, f.apis, zap.NewNop())
	f.api = &model.ApiDefinition{Name: "orders", SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"orders","context_path":"/orders","endpoint":{"nodes":{"approved:80":1}},` +
			`"flows":[{"id":"f1","name":"list","entrypoint":{"uri":"/list","methods":["GET"]},"policies":[]}]}`)}
	if err := f.defs.Create(f.ctx, f.api); err != nil {
		t.Fatal(err)
	}
	if _, err := f.apis.Deploy(f.ctx, f.api.ID, f.src, &f.user); err != nil {
		t.Fatal(err)
	}
	p, err := f.promotions.Create(f.ctx, &model.CreatePromotionRequest{ApiDefinitionID: f.api.ID, SourceEnvID: f.src, TargetEnvID: f.dst}, f.user)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.promotions.Review(f.ctx, p.ID, "approve", f.user, "ok"); err != nil {
		t.Fatal(err)
	}
	return f, p
}

// edit changes the API's editable definition, as the console saves it.
func (f promotionFixture) edit(t *testing.T, change func(string) string) {
	t.Helper()
	cur, err := f.defs.GetByID(f.ctx, f.api.ID)
	if err != nil {
		t.Fatal(err)
	}
	def := change(string(cur.Definition))
	if def == string(cur.Definition) {
		t.Fatalf("edit changed nothing in %s", cur.Definition)
	}
	if err := f.defs.Update(f.ctx, f.api.ID, cur.Name, cur.Description, json.RawMessage(def), "modified"); err != nil {
		t.Fatal(err)
	}
}

func (f promotionFixture) list(t *testing.T, env uuid.UUID, kind string) []json.RawMessage {
	t.Helper()
	got, err := f.store.List(f.ctx, env, kind)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func laterNode(def string) string { return strings.Replace(def, "approved:80", "later:80", 1) }

// What was approved is what goes out: an edit made after the approval stays
// in the editable definition and out of the target.
func TestPromotionDeploysTheApprovedSnapshot(t *testing.T) {
	f, p := newPromotionFixture(t)
	f.edit(t, laterNode)
	if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
		t.Fatal(err)
	}

	services := f.list(t, f.dst, "services")
	if len(services) != 1 || !strings.Contains(string(services[0]), "approved:80") {
		t.Fatalf("target services: %s", services)
	}
	if d, _ := f.deps.GetByAPIAndEnv(f.ctx, f.api.ID, f.dst); d == nil || !strings.Contains(string(d.DefinitionSnapshot), "approved:80") {
		t.Fatalf("target deployment record: %+v", d)
	}
	// the edit is kept, and still shows as not deployed
	cur, _ := f.defs.GetByID(f.ctx, f.api.ID)
	if !strings.Contains(string(cur.Definition), "later:80") || cur.SyncStatus == "synced" {
		t.Fatalf("editable definition %s, %q", cur.Definition, cur.SyncStatus)
	}
	// the source is untouched
	if s := f.list(t, f.src, "services"); len(s) != 1 || !strings.Contains(string(s[0]), "approved:80") {
		t.Fatalf("source services: %s", s)
	}
}

// The target's routes from a promotion are the target's to clean up: a later
// deploy of a definition whose flows changed leaves no route behind.
func TestDeployAfterPromotionRemovesTheSnapshotsRoutes(t *testing.T) {
	f, p := newPromotionFixture(t)
	// after the approval, the flow is replaced by another one
	f.edit(t, func(def string) string {
		var d map[string]any
		_ = json.Unmarshal([]byte(def), &d)
		d["flows"] = []any{map[string]any{"id": "f2", "name": "get", "entrypoint": map[string]any{"uri": "/get", "methods": []any{"GET"}}, "policies": []any{}}}
		out, _ := json.Marshal(d)
		return string(out)
	})
	if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
		t.Fatal(err)
	}
	if r := f.list(t, f.dst, "routes"); len(r) != 1 || !strings.Contains(string(r[0]), "/orders/list") {
		t.Fatalf("target routes after the promotion: %s", r)
	}

	if _, err := f.apis.Deploy(f.ctx, f.api.ID, f.dst, &f.user); err != nil {
		t.Fatal(err)
	}
	r := f.list(t, f.dst, "routes")
	if len(r) != 1 || !strings.Contains(string(r[0]), "/orders/get") {
		t.Fatalf("target routes after the deploy: %s", r)
	}
}

// Without an edit since the approval, a promotion is an ordinary deploy.
func TestPromotionWithoutEditsIsSynced(t *testing.T) {
	f, p := newPromotionFixture(t)
	before, _ := f.defs.GetByID(f.ctx, f.api.ID)
	if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
		t.Fatal(err)
	}
	cur, _ := f.defs.GetByID(f.ctx, f.api.ID)
	if cur.SyncStatus != "synced" {
		t.Fatalf("sync status %q", cur.SyncStatus)
	}
	var a, b any
	_ = json.Unmarshal(before.Definition, &a)
	_ = json.Unmarshal(cur.Definition, &b)
	if !jsonEqual(a, b) {
		t.Fatalf("definition changed: %s -> %s", before.Definition, cur.Definition)
	}
	if s := f.list(t, f.dst, "services"); len(s) != 1 || !strings.Contains(string(s[0]), "approved:80") {
		t.Fatalf("target services: %s", s)
	}
}
