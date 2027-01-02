// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/fuseone/api-gateway/internal/model"
)

// committedOverlap stores route id as an earlier release could have, past
// every check: an overlap already there.
func (f *adhesionFixture) committedOverlap(id, value string) {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	f.must(err)
	defer tx.Rollback(f.ctx) //nolint:errcheck
	_, err = tx.Exec(f.ctx, `SELECT set_config('fuseone.gateway_writer', 'checked', true)`)
	f.must(err)
	_, err = tx.Exec(f.ctx, `UPDATE gateway_config_revisions SET revision = revision + 1 WHERE environment_id = $1`, f.env)
	f.must(err)
	_, err = tx.Exec(f.ctx, `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
		SELECT $1, 'routes', $2, $3, revision FROM gateway_config_revisions WHERE environment_id = $1`, f.env, id, value)
	f.must(err)
	f.must(tx.Commit(f.ctx))
}

func isOverlap(err error) bool {
	var o *RouteOverlapError
	return errors.As(err, &o) && errors.Is(err, ErrRouteOverlap)
}

// An overlap committed before the check existed shows in the adhesion
// state, blocks every change but its resolution, and leaves the plans'
// own operations alone.
func TestAnOverlapAlreadyThereIsShownAndOnlyResolved(t *testing.T) {
	f, api := adheredOrders(t, "/list")
	f.committedOverlap("x", `{"id":"x","uri":"/orders/*"}`)
	f.committedOverlap("z", `{"id":"z","uri":"/*","priority":10}`)

	st, err := f.svc.AdhesionState(f.ctx, api.ID, f.env)
	f.must(err)
	var named []string
	for _, b := range st.Blockers {
		if b.Code == BlockOverlappingRoute {
			named = append(named, b.Resource)
		}
	}
	if !slices.Equal(named, []string{"routes/x", "routes/z"}) {
		t.Fatalf("adhesion state blockers %+v", st.Blockers)
	}

	// Nothing else changes while it lasts: no other route, no other
	// API's deployment or adhesion, no redeployment of the API.
	if _, err := f.store.Put(f.ctx, f.env, "routes", "y", json.RawMessage(`{"id":"y","uri":"/billing/*"}`)); !isOverlap(err) {
		t.Fatalf("a route apart: %v", err)
	}
	billing := f.apiAt("billing", "/billing", "/*", `["GET"]`)
	if _, err := f.svc.Deploy(f.ctx, billing.ID, f.env, &f.admin); !isOverlap(err) {
		t.Fatalf("another API's deployment: %v", err)
	}
	if _, err := f.svc.Adhere(f.ctx, billing.ID, f.env, &f.admin); err == nil {
		t.Fatal("another API adhered")
	}
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin); err == nil {
		t.Fatal("the API was redeployed over its overlap")
	}
	// Nor can a resolution of one overlap bring another.
	if _, err := f.store.Put(f.ctx, f.env, "routes", "x", json.RawMessage(`{"id":"x","uri":"/orders/list"}`)); !isOverlap(err) {
		t.Fatalf("moved, still over: %v", err)
	}

	// Each resolution passes, one at a time; then everything does.
	if _, err := f.store.Put(f.ctx, f.env, "routes", "x", json.RawMessage(`{"id":"x","uri":"/orders/*","methods":["DELETE"]}`)); err != nil {
		t.Fatalf("x moved apart: %v", err)
	}
	if _, err := f.store.Delete(f.ctx, f.env, "routes", "z"); err != nil {
		t.Fatalf("z removed: %v", err)
	}
	st, err = f.svc.AdhesionState(f.ctx, api.ID, f.env)
	f.must(err)
	if len(st.Blockers) != 0 {
		t.Fatalf("resolved, blockers %+v", st.Blockers)
	}
	if _, err := f.svc.Deploy(f.ctx, billing.ID, f.env, &f.admin); err != nil {
		t.Fatalf("after the resolution: %v", err)
	}
}

// Revoking a key, pausing and closing a subscription, closing a plan:
// none waits for an overlap to be resolved.
func TestAnOverlapAlreadyThereLeavesRevocationsAlone(t *testing.T) {
	f, api := adheredOrders(t, "/list")
	p, err := f.plans.CreatePlan(f.ctx, f.admin, api.ID, PlanInput{Slug: "pro", Security: model.PlanSecurityAPIKey,
		Validation: "auto", Name: "PRO", Draft: []byte(`{}`)})
	f.must(err)
	_, _, err = f.plans.FreezeRevision(f.ctx, f.admin, p.ID, p.Version)
	f.must(err)
	p, err = f.plans.GetPlan(f.ctx, p.ID)
	f.must(err)
	p, err = f.plans.SetPlanStatus(f.ctx, p.ID, p.Version, PlanActionPublish)
	f.must(err)
	app, err := f.plans.CreateApplication(f.ctx, f.admin, ApplicationInput{Slug: "app-a", Name: "app-a", Owner: f.admin})
	f.must(err)
	sub, err := f.plans.RequestSubscription(f.ctx, f.admin, SubscriptionRequest{Plan: p.ID, Application: app.ID, Environment: f.env})
	f.must(err)
	key, err := f.plans.IssueKey(f.ctx, f.admin, sub.ID, sub.Version, PlanKeyOptions{})
	f.must(err)

	f.committedOverlap("x", `{"id":"x","uri":"/orders/*"}`)

	if _, err := f.plans.RevokeKey(f.ctx, f.admin, key.Key.ID, "test"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	sub, err = f.plans.GetSubscription(f.ctx, sub.ID)
	f.must(err)
	if sub, err = f.plans.DecideSubscription(f.ctx, f.admin, sub.ID, sub.Version, SubscriptionPause); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if _, err = f.plans.DecideSubscription(f.ctx, f.admin, sub.ID, sub.Version, SubscriptionClose); err != nil {
		t.Fatalf("close: %v", err)
	}
	p, err = f.plans.GetPlan(f.ctx, p.ID)
	f.must(err)
	if _, err := f.plans.SetPlanStatus(f.ctx, p.ID, p.Version, PlanActionClose); err != nil {
		t.Fatalf("close plan: %v", err)
	}
}
