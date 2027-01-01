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
	TargetAbsent bool `json:"target_absent"`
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
