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

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// Preserve the real gateway store. Only interpose on the write under test.
type reviewPromotionStore struct {
	AdminStore
	before func(repository.Write) error
}

func (r reviewPromotionStore) Write(ctx context.Context, env uuid.UUID, w repository.Write) (int64, error) {
	if err := r.before(w); err != nil {
		return 0, err
	}
	return r.AdminStore.Write(ctx, env, w)
}

func TestReviewPromotionEditDuringPublish(t *testing.T) {
	f, p := newPromotionFixture(t)
	edited := false
	f.apis.registry.SetStore(reviewPromotionStore{f.store, func(w repository.Write) error {
		if w.Kind == "services" && !edited {
			edited = true
			_, err := f.apis.Update(f.ctx, f.api.ID, &model.UpdateApiDefinitionRequest{Name: "orders edited", Description: "saved during deployment", Definition: json.RawMessage(laterNode(string(p.DefinitionSnapshot)))})
			return err
		}
		return nil
	}})
	if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
		t.Fatal(err)
	}
	if !edited {
		t.Fatal("did not exercise a concurrent save")
	}
	got, err := f.defs.GetByID(f.ctx, f.api.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "orders edited" || !strings.Contains(string(got.Definition), "later:80") || got.SyncStatus != "out_of_sync" {
		t.Fatalf("edit lost or marked synced: name=%s status=%s later=%t", got.Name, got.SyncStatus, strings.Contains(string(got.Definition), "later:80"))
	}
	if s := f.list(t, f.dst, "services"); len(s) != 1 || !strings.Contains(string(s[0]), "approved:80") {
		t.Fatalf("target not on approved snapshot: %s", s)
	}
}

// A deployment at the destination can own different routes than the most
// recent deployment of the shared definition.
func reviewSwapFlow(t *testing.T, f promotionFixture) {
	t.Helper()
	f.edit(t, func(def string) string {
		var d map[string]any
		if err := json.Unmarshal([]byte(def), &d); err != nil {
			t.Fatal(err)
		}
		d["flows"] = []any{map[string]any{"id": "f2", "name": "other", "entrypoint": map[string]any{"uri": "/other", "methods": []any{"GET"}}, "policies": []any{}}}
		out, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	})
}

func TestReviewPromotionDeleteFailureKeepsPriorRecord(t *testing.T) {
	f, p := newPromotionFixture(t)
	reviewSwapFlow(t, f)
	if _, err := f.apis.Deploy(f.ctx, f.api.ID, f.dst, &f.user); err != nil {
		t.Fatal(err)
	}
	before, err := f.deps.GetByAPIAndEnv(f.ctx, f.api.ID, f.dst)
	if err != nil || before == nil {
		t.Fatal("missing prior deployment", err)
	}
	f.apis.registry.SetStore(reviewPromotionStore{f.store, func(w repository.Write) error {
		if w.Kind == "routes" && w.Delete {
			return errors.New("simulated cleanup error")
		}
		return nil
	}})
	_, execErr := f.promotions.Execute(f.ctx, p.ID, f.user)
	now, err := f.promotions.GetByID(f.ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	after, err := f.deps.GetByAPIAndEnv(f.ctx, f.api.ID, f.dst)
	if err != nil || after == nil {
		t.Fatal("missing target record", err)
	}
	if execErr == nil || now.Status != model.PromotionFailed || string(before.RouteIDs) != string(after.RouteIDs) {
		t.Fatalf("cleanup failed: execute=%v status=%s active routes=%d prior IDs retained=%v", execErr, now.Status, len(f.list(t, f.dst, "routes")), string(before.RouteIDs) == string(after.RouteIDs))
	}
	// A retry must see just the prior destination resources.
	if routes := f.list(t, f.dst, "routes"); len(routes) != 1 || !strings.Contains(string(routes[0]), "/orders/other") {
		t.Fatalf("partial target changes after failed promotion: %d routes", len(routes))
	}

}

func TestReviewPromotionDoesNotDeleteAnotherEnvironmentsID(t *testing.T) {
	f, p := newPromotionFixture(t)
	reviewSwapFlow(t, f)
	if _, err := f.apis.Deploy(f.ctx, f.api.ID, f.src, &f.user); err != nil {
		t.Fatal(err)
	}
	src, err := f.deps.GetByAPIAndEnv(f.ctx, f.api.ID, f.src)
	if err != nil || src == nil {
		t.Fatal(err)
	}
	var ids []string
	if err = json.Unmarshal(src.RouteIDs, &ids); err != nil || len(ids) != 1 {
		t.Fatal("unexpected route IDs", err)
	}
	// IDs are local to an environment. No deployment of this API owns the
	// route at the destination.
	client, err := f.apis.getClient(f.ctx, f.dst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.CreateWithID(f.ctx, "routes", ids[0], json.RawMessage(`{"name":"independent","uri":"/independent","status":1}`)); err != nil {
		t.Fatal(err)
	}
	if _, err = f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
		t.Fatal(err)
	}
	raw, ok, err := f.store.Get(f.ctx, f.dst, "routes", ids[0])
	if err != nil || !ok || !strings.Contains(string(raw), "/independent") {
		t.Fatalf("unrelated route removed or replaced: present=%v err=%v", ok, err)
	}
}

func TestReviewPromotionWithoutSourceDeploymentReusesService(t *testing.T) {
	f, _ := newPromotionFixture(t)
	// No deployment exists for this second API. Promotion falls back to its
	// editable definition, which doesn't have any generated IDs.
	api, err := f.apis.Create(f.ctx, &model.CreateApiDefinitionRequest{Name: "unpublished", Definition: json.RawMessage(`{"name":"unpublished","endpoint":{"nodes":{"approved:80":1}},"flows":[{"id":"single","name":"list","entrypoint":{"uri":"/new","methods":["GET"]}}]}`)}, &f.user)
	if err != nil {
		t.Fatal(err)
	}
	f.api = api
	p, err := f.promotions.Create(f.ctx, &model.CreatePromotionRequest{ApiDefinitionID: api.ID, SourceEnvID: f.src, TargetEnvID: f.dst}, f.user)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.promotions.Review(f.ctx, p.ID, "approve", f.user, ""); err != nil {
		t.Fatal(err)
	}
	f.edit(t, laterNode)
	if _, err = f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
		t.Fatal(err)
	}
	before, err := f.deps.GetByAPIAndEnv(f.ctx, api.ID, f.dst)
	if err != nil || before == nil {
		t.Fatal(err)
	}
	if _, err = f.apis.Deploy(f.ctx, api.ID, f.dst, &f.user); err != nil {
		t.Fatal(err)
	}
	after, err := f.deps.GetByAPIAndEnv(f.ctx, api.ID, f.dst)
	if err != nil || after == nil {
		t.Fatal(err)
	}
	services := f.list(t, f.dst, "services")
	if len(services) != 1 || after.ServiceID == nil || before.ServiceID == nil || *after.ServiceID != *before.ServiceID || !strings.Contains(string(services[0]), "later:80") {
		t.Fatalf("services after next deploy=%d same id=%v", len(services), after.ServiceID != nil && before.ServiceID != nil && *after.ServiceID == *before.ServiceID)
	}
}

// Publishing an older snapshot must not take over an unrelated route
// already present at the destination under the same ID.
func TestReviewPromotionDoesNotOverwriteTargetRoute(t *testing.T) {
	f, p := newPromotionFixture(t)
	f.edit(t, laterNode)
	d, err := f.deps.GetByAPIAndEnv(f.ctx, f.api.ID, f.src)
	if err != nil || d == nil {
		t.Fatal(err)
	}
	var ids []string
	if err = json.Unmarshal(d.RouteIDs, &ids); err != nil || len(ids) != 1 {
		t.Fatal(err)
	}
	client, err := f.apis.getClient(f.ctx, f.dst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.CreateWithID(f.ctx, "routes", ids[0], json.RawMessage(`{"name":"independent","uri":"/independent","status":1}`)); err != nil {
		t.Fatal(err)
	}
	_, execErr := f.promotions.Execute(f.ctx, p.ID, f.user)
	got, ok, err := f.store.Get(f.ctx, f.dst, "routes", ids[0])
	if err != nil || !ok || !strings.Contains(string(got), "/independent") {
		t.Fatalf("promotion took over an unrelated route: exec=%v present=%v err=%v", execErr, ok, err)
	}
	if execErr == nil && len(f.list(t, f.dst, "routes")) != 2 {
		t.Fatal("promotion succeeded without publishing the API")
	}
}

func TestReviewPromotionDeleteAPIOnDefault(t *testing.T) {
	f, p := newPromotionFixture(t)
	if err := repository.NewEnvironmentRepository(f.pool).SetDefault(f.ctx, f.dst); err != nil {
		t.Fatal(err)
	}
	reviewSwapFlow(t, f)
	if _, err := f.apis.Deploy(f.ctx, f.api.ID, f.src, &f.user); err != nil {
		t.Fatal(err)
	}
	if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
		t.Fatal(err)
	}
	if err := f.apis.Delete(f.ctx, f.api.ID); err != nil {
		t.Fatal(err)
	}
	if r, s := f.list(t, f.dst, "routes"), f.list(t, f.dst, "services"); len(r) != 0 || len(s) != 0 {
		t.Fatalf("deleted API still live in default: routes=%d services=%d", len(r), len(s))
	}
}

// Reading api_deployments succeeds. Only the final insert fails, after
// the gateway has processed both the service and the route.
func TestReviewPromotionRejectsLateRecordFailure(t *testing.T) {
	f, p := newPromotionFixture(t)
	f.edit(t, laterNode)
	if _, err := f.pool.Exec(f.ctx, `ALTER TABLE api_deployments ADD CONSTRAINT reject_review_insert CHECK (false) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err == nil || !strings.Contains(err.Error(), "reject_review_insert") {
		t.Fatalf("expected rejection of the deployment insert, got %v", err)
	}
	rev, err := f.store.Revision(f.ctx, f.dst)
	if err != nil {
		t.Fatal(err)
	}
	if r, s := f.list(t, f.dst, "routes"), f.list(t, f.dst, "services"); rev != 0 || len(r) != 0 || len(s) != 0 {
		t.Fatalf("deployment insert failed but changes were published: revision=%d routes=%d services=%d", rev, len(r), len(s))
	}
	if _, err = f.pool.Exec(f.ctx, `ALTER TABLE api_deployments DROP CONSTRAINT reject_review_insert`); err != nil {
		t.Fatal(err)
	}
	retry, err := f.promotions.Create(f.ctx, &model.CreatePromotionRequest{ApiDefinitionID: f.api.ID, SourceEnvID: f.src, TargetEnvID: f.dst}, f.user)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.promotions.Review(f.ctx, retry.ID, "approve", f.user, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = f.promotions.Execute(f.ctx, retry.ID, f.user); err != nil {
		t.Fatal(err)
	}
	if r, s := f.list(t, f.dst, "routes"), f.list(t, f.dst, "services"); len(r) != 1 || len(s) != 1 {
		t.Fatalf("unexpected resources after retry: routes=%d services=%d", len(r), len(s))
	}
}
