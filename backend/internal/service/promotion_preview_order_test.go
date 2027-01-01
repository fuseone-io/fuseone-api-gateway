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

// catchAll registers, in the target, a route that covers the API's.
func (p *planPromotionFixture) catchAll() {
	p.t.Helper()
	_, err := p.store.Put(p.ctx, p.env, "routes", "catch-all", json.RawMessage(`{"id":"catch-all","uri":"/orders/*","upstream":{"nodes":{"legacy:80":1}}}`))
	p.must(err)
}

func (p *planPromotionFixture) status(r *model.PromotionRequest) string {
	p.t.Helper()
	cur, err := p.promos.GetByID(p.ctx, r.ID)
	p.must(err)
	return cur.Status
}

// A preview whose target now fits is stale, and says so, whatever else
// the target would refuse in a new deployment: it keeps its approval.
func TestAPreviewIsStaleOnceItFitsWhateverElseTheTargetRefuses(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	_, err := p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	preview := p.approved(api.ID)
	_, err = p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	client, err := p.svc.getClient(p.ctx, p.env)
	p.must(err)
	p.must(p.deps.RemovePublication(p.ctx, api.ID, p.env, func(ctx context.Context, d model.ApiDeployment) error {
		return removeDeployment(ctx, client, d)
	}))
	p.catchAll()
	for range 2 {
		_, err = p.promos.Execute(p.ctx, preview.ID, p.admin)
		if !errors.Is(err, ErrPromotionReviewStale) || errors.Is(err, ErrPromotionPlans) {
			t.Fatalf("execute = %v, want the review stale", err)
		}
		if s := p.status(preview); s != model.PromotionApproved {
			t.Fatalf("status = %s", s)
		}
	}
}

// While the target's mode still does not fit, the refusal says what to do
// first, whatever else the target would refuse.
func TestAPreviewThatStillDoesNotFitSaysSoFirst(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	_, err := p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	preview := p.approved(api.ID)
	p.catchAll()
	_, err = p.promos.Execute(p.ctx, preview.ID, p.admin)
	if !errors.Is(err, ErrPromotionPlans) {
		t.Fatalf("execute = %v, want the plans mode refusal", err)
	}
	if s := p.status(preview); s != model.PromotionApproved {
		t.Fatalf("status = %s", s)
	}
}

// A review that cannot be read is refused before the target is checked.
func TestAnUnreadableReviewIsRefusedBeforeTheTargetIsChecked(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	_, err := p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	_, err = p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	r := p.approved(api.ID)
	_, err = p.pool.Exec(p.ctx, `UPDATE promotion_requests SET diff_summary = '{"plans":"unreadable"}' WHERE id = $1`, r.ID)
	p.must(err)
	client, err := p.svc.getClient(p.ctx, p.env)
	p.must(err)
	p.must(p.deps.RemovePublication(p.ctx, api.ID, p.env, func(ctx context.Context, d model.ApiDeployment) error {
		return removeDeployment(ctx, client, d)
	}))
	p.catchAll()
	_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
	if !errors.Is(err, ErrPromotionReviewStale) {
		t.Fatalf("execute = %v, want the review stale", err)
	}
	if s := p.status(r); s != model.PromotionApproved {
		t.Fatalf("status = %s", s)
	}
}
