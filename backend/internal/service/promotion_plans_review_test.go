// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/model"
)

type reviewedPlans struct {
	TargetAbsent bool   `json:"target_absent"`
	PlansRefusal string `json:"plans_refusal"`
	Plans        *struct {
		Mode      struct{ From, To string }
		Revisions []struct {
			PlanID   uuid.UUID `json:"plan_id"`
			From, To *int
		}
	}
}

func (p *planPromotionFixture) reviewed(r *model.PromotionRequest) reviewedPlans {
	p.t.Helper()
	var d reviewedPlans
	if len(r.DiffSummary) == 0 || string(r.DiffSummary) == "null" {
		p.t.Fatalf("no diff for the approver: %s", r.DiffSummary)
	}
	p.must(json.Unmarshal(r.DiffSummary, &d))
	return d
}

// A first promotion shows what it carries: the target is absent, its mode
// none, and every plan added at the revision the source serves.
func TestAFirstPromotionShowsTheTargetAbsentAndEveryPlanAdded(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	gold := p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	_, err := p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	d := p.reviewed(p.approved(api.ID))
	if !d.TargetAbsent || d.Plans == nil || d.Plans.Mode.From != "none" || d.Plans.Mode.To != model.AuthModePlans {
		t.Fatalf("diff %+v", d)
	}
	if len(d.Plans.Revisions) != 1 || d.Plans.Revisions[0].PlanID != gold.ID || d.Plans.Revisions[0].From != nil ||
		d.Plans.Revisions[0].To == nil || *d.Plans.Revisions[0].To != 1 {
		t.Fatalf("revisions %+v", d.Plans.Revisions)
	}
}

// What the approver saw is what runs: a target whose plans moved since
// (a revision deployed there) refuses the execution, which stays approved;
// one that did not move runs it.
func TestAPromotionIsRefusedWhenTheTargetMovedSinceItsReview(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	gold := p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	_, err := p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	p.revise(gold.ID, "200")
	_, err = p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	moved := p.approved(api.ID)

	p.revise(gold.ID, "300")
	_, err = p.svc.Deploy(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	if got := p.served(api.ID)[gold.ID]; got != 3 {
		t.Fatalf("target setup: %d", got)
	}
	if _, err := p.promos.Execute(p.ctx, moved.ID, p.admin); !errors.Is(err, ErrPromotionReviewStale) {
		t.Fatalf("execute: %v, want the review stale", err)
	}
	if got, _ := p.promos.GetByID(p.ctx, moved.ID); got.Status != model.PromotionApproved {
		t.Fatalf("status %s", got.Status)
	}
	if got := p.served(api.ID)[gold.ID]; got != 3 {
		t.Fatalf("the target changed: %d", got)
	}

	fresh := p.approved(api.ID)
	if _, err := p.promos.Execute(p.ctx, fresh.ID, p.admin); err != nil {
		t.Fatal(err)
	}
	if got := p.served(api.ID)[gold.ID]; got != 2 {
		t.Fatalf("served %d after the promotion", got)
	}
}

// A promotion that cannot run as it is says so when it is requested, with
// what the operator does first: here, a plans source into a target that
// did not adhere. Once the target adhered, a new request runs.
func TestAPromotionThatCannotRunSaysWhyWhenRequested(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	_, err := p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	first := p.approved(api.ID)
	if d := p.reviewed(first); d.PlansRefusal != "adhere_target" || !d.TargetAbsent {
		t.Fatalf("first promotion into an undeployed target: %+v", d)
	}
	_, err = p.promos.Execute(p.ctx, first.ID, p.admin)
	if !errors.Is(err, ErrPromotionPlans) {
		t.Fatalf("execute = %v", err)
	}
	_, err = p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	fresh := p.approved(api.ID)
	if d := p.reviewed(fresh); d.PlansRefusal != "" {
		t.Fatalf("after the adhesion: %+v", d)
	}
	_, err = p.promos.Execute(p.ctx, fresh.ID, p.admin)
	p.must(err)
}

// A legacy source into a target that adhered says it would take it back.
func TestAPromotionBackToLegacySaysSoWhenRequested(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	_, err := p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	_, err = p.svc.Deploy(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	r := p.approved(api.ID)
	if d := p.reviewed(r); d.PlansRefusal != "legacy_target" {
		t.Fatalf("legacy into an adhered target: %+v", d)
	}
	if _, err := p.promos.Execute(p.ctx, r.ID, p.admin); !errors.Is(err, ErrPromotionPlans) {
		t.Fatalf("execute = %v", err)
	}
}

// A plan closed before the request serves nowhere, before or after: the
// review does not list it, even where only one side still records it.
func TestAPlanClosedBeforeTheRequestIsNotListed(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	gold := p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	silver := p.plan(api.ID, "silver", model.PlanSecurityAPIKey, false)
	_, err := p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	_, err = p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	current, err := p.plans.GetServedPlan(p.ctx, gold.ID)
	p.must(err)
	_, _, err = p.plans.ClosePlan(p.ctx, gold.ID, current.Version)
	p.must(err)
	// The source is deployed again without the closed plan; the target
	// still records its pair.
	p.revise(silver.ID, "300")
	_, err = p.svc.Deploy(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	r := p.approved(api.ID)
	d := p.reviewed(r)
	if d.Plans == nil {
		t.Fatal("no plans in the review")
	}
	for _, c := range d.Plans.Revisions {
		if c.PlanID == gold.ID {
			t.Fatalf("closed plan listed: %+v", c)
		}
	}
	if len(d.Plans.Revisions) != 1 || d.Plans.Revisions[0].PlanID != silver.ID {
		t.Fatalf("revisions %+v", d.Plans.Revisions)
	}
	_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
	p.must(err)
	if served := p.served(api.ID); served[gold.ID] != 0 || served[silver.ID] != 2 {
		t.Fatalf("served %v", served)
	}
}
