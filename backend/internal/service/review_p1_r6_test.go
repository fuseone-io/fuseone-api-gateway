// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"testing"

	"github.com/fuseone/api-gateway/internal/model"
)

// Review and execution need the union, even when one side lists no ID.
func TestReviewP1R6ClosedOnlyInOneDiff(t *testing.T) {
	for _, side := range []string{"stored", "current"} {
		t.Run(side, func(t *testing.T) {
			p := newPlanPromotionFixture(t)
			api := p.api("[]")
			if side == "stored" {
				_, err := p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
				p.must(err)
			}
			plan := p.plan(api.ID, "silver", model.PlanSecurityAPIKey, false)
			_, err := p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
			p.must(err)
			if side == "current" {
				_, err = p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
				p.must(err)
			}
			r := p.approved(api.ID)
			d := p.reviewed(r)
			if d.Plans == nil || d.PlansRefusal != "" || (len(d.Plans.Revisions) == 1) != (side == "stored") {
				t.Fatalf("unexpected review: %+v", d)
			}
			current, err := p.plans.GetServedPlan(p.ctx, plan.ID)
			p.must(err)
			_, _, err = p.plans.ClosePlan(p.ctx, plan.ID, current.Version)
			p.must(err)
			_, err = p.svc.Deploy(p.ctx, api.ID, p.env, &p.admin)
			p.must(err)
			_, dest, err := p.deps.DeploymentState(p.ctx, api.ID, p.env)
			p.must(err)
			src, err := p.promos.promoRepo.SlotPlans(p.ctx, r.ID, "promoted")
			p.must(err)
			now := diffPlans(dest, true, src)
			if now == nil || (len(now.Revisions) == 1) != (side == "current") {
				t.Fatalf("unexpected target: %+v", now)
			}
			t.Logf("recorded changes=%d, current changes=%d", len(d.Plans.Revisions), len(now.Revisions))
			_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
			p.must(err)
			if len(p.served(api.ID)) != 0 {
				t.Fatal("promotion revived a closed plan")
			}
			_, err = p.promos.Rollback(p.ctx, r.ID, p.admin)
			p.must(err)
			if len(p.served(api.ID)) != 0 {
				t.Fatal("rollback revived a closed plan")
			}
		})
	}
}
