// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/fuseone/api-gateway/internal/model"
)

// A closure may be ignored, but an independent change to a live plan
// still needs a new review. A fresh promotion and rollback keep it closed.
func TestReviewP1R5ClosedAndLivePlanChanged(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	left := p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	live := p.plan(api.ID, "silver", model.PlanSecurityAPIKey, false)
	_, err := p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	p.revise(left.ID, "100")
	p.revise(live.ID, "200")
	_, err = p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	r := p.approved(api.ID)
	if d := p.reviewed(r); d.Plans == nil || len(d.Plans.Revisions) != 2 || d.PlansRefusal != "" {
		t.Fatalf("review: %+v", d)
	}
	cur, err := p.plans.GetServedPlan(p.ctx, left.ID)
	p.must(err)
	_, _, err = p.plans.ClosePlan(p.ctx, left.ID, cur.Version)
	p.must(err)
	p.revise(live.ID, "300")
	_, err = p.svc.Deploy(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
	if !errors.Is(err, ErrPromotionReviewStale) {
		t.Fatalf("execute: %v", err)
	}
	original, err := p.promos.GetByID(p.ctx, r.ID)
	p.must(err)
	if original.Status != model.PromotionApproved {
		t.Fatalf("status: %s", original.Status)
	}
	check := func(want int) {
		t.Helper()
		got := p.served(api.ID)
		if len(got) != 1 || got[live.ID] != want {
			t.Fatalf("expected silver %d only, got %v", want, got)
		}
	}
	check(3)
	fresh := p.approved(api.ID)
	if d := p.reviewed(fresh); d.Plans == nil || len(d.Plans.Revisions) != 1 || d.Plans.Revisions[0].PlanID != live.ID {
		t.Fatalf("review: %+v", d)
	}
	_, err = p.promos.Execute(p.ctx, fresh.ID, p.admin)
	p.must(err)
	check(2)
	_, err = p.promos.Rollback(p.ctx, fresh.ID, p.admin)
	p.must(err)
	check(3)
	t.Log("stale review kept live revision 3, fresh review deployed 2, rollback restored 3; closed plan absent")
}

// The review decision and execution are separate. An unrecorded source
// cannot be promoted into a target governed by plans.
func TestReviewP1R5PreviewUnrecordedSource(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	live := p.plan(api.ID, "silver", model.PlanSecurityAPIKey, false)
	_, err := p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	r := p.approved(api.ID)
	if d := p.reviewed(r); d.PlansRefusal != "unrecorded" {
		t.Fatalf("refusal: %q", d.PlansRefusal)
	}
	_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
	if !errors.Is(err, ErrPromotionPlans) {
		t.Fatalf("execute: %v", err)
	}
	current, err := p.promos.GetByID(p.ctx, r.ID)
	p.must(err)
	if current.Status != model.PromotionApproved || p.served(api.ID)[live.ID] != 1 {
		t.Fatal("refused preview changed approval or target")
	}
	t.Log("unrecorded preview approved, execution refused, target kept revision 1")
}

// Adhesion belongs to the API and its environment. It can survive the
// removal of a deployment, for example during cleanup of multiple targets.
// A missing deployment alone cannot tell the console to refuse a request.
func TestReviewP1R5AdheredDestinationWithoutDeployment(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	_, err := p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	client, err := p.svc.getClient(p.ctx, p.env)
	p.must(err)
	p.must(p.deps.RemovePublication(p.ctx, api.ID, p.env, func(ctx context.Context, d model.ApiDeployment) error {
		return removeDeployment(ctx, client, d)
	}))
	if !p.adhered(api.ID) {
		t.Fatal("expected the adhesion to remain")
	}
	live := p.plan(api.ID, "silver", model.PlanSecurityAPIKey, false)
	_, err = p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	r := p.approved(api.ID)
	d := p.reviewed(r)
	if !d.TargetAbsent || d.Plans == nil || d.Plans.Mode.From != "none" || d.Plans.Mode.To != "plans" || d.PlansRefusal != "" {
		t.Fatalf("review: %+v", d)
	}
	_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
	p.must(err)
	if p.served(api.ID)[live.ID] != 1 {
		t.Fatal("expected live revision 1")
	}
	t.Log("adhered target without deployment: none to plans with no refusal, execution succeeded")
}
