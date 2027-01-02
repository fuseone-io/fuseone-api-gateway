// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/fuseone/api-gateway/internal/model"
)

// The recorded refusal is known before any attempt to publish routes.
// A separate reason to refuse a new deployment must not consume the approval.
func TestReviewP1R6PreviewBeforeRouteChecks(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	_, err := p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	preview := p.approved(api.ID)
	if d := p.reviewed(preview); !d.TargetAbsent || d.PlansRefusal != "adhere_target" {
		t.Fatalf("expected a preview, got %+v", d)
	}
	// Same cleanup step as TestReviewP1R5AdheredDestinationWithoutDeployment.
	_, err = p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	client, err := p.svc.getClient(p.ctx, p.env)
	p.must(err)
	p.must(p.deps.RemovePublication(p.ctx, api.ID, p.env, func(ctx context.Context, d model.ApiDeployment) error {
		return removeDeployment(ctx, client, d)
	}))
	if !p.adhered(api.ID) || p.routes() != 0 {
		t.Fatal("expected an adhered target without routes")
	}
	// A different route now covers /orders/list in the target.
	_, err = p.store.Put(p.ctx, p.env, "routes", "catch-all", json.RawMessage(`{"id":"catch-all","uri":"/orders/*","upstream":{"nodes":{"legacy:80":1}}}`))
	p.must(err)
	_, runErr := p.promos.Execute(p.ctx, preview.ID, p.admin)
	current, err := p.promos.GetByID(p.ctx, preview.ID)
	p.must(err)
	after, err := p.deps.GetByAPIAndEnv(p.ctx, api.ID, p.env)
	p.must(err)
	t.Logf("preview: execute=%v, target deployed=%t, routes=%d, status=%s", runErr, after != nil, p.routes(), current.Status)
	if (!errors.Is(runErr, ErrPromotionPlans) && !errors.Is(runErr, ErrPromotionReviewStale)) || current.Status != model.PromotionApproved || after != nil || p.routes() != 1 {
		t.Error("expected a recoverable preview conflict, with approval and target unchanged")
	}
	// A fresh request must still undergo the normal route check.
	fresh := p.approved(api.ID)
	if d := p.reviewed(fresh); d.PlansRefusal != "" {
		t.Fatalf("unexpected fresh refusal: %s", d.PlansRefusal)
	}
	_, err = p.promos.Execute(p.ctx, fresh.ID, p.admin)
	if got := refusedCodes(t, err); len(got) != 1 || got[0] != BlockOverlappingRoute {
		t.Fatalf("fresh request: %v", err)
	}
}
