// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/fuseone/api-gateway/internal/model"
)

// A plan mode approval compared identical upstreams. Only the destination
// definition changed after review, with the plan revision held constant.
func TestReviewP1R4ObserveDestinationOnlyUpstreamChange(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	gold := p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	_, err := p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	_, err = p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	r := p.approved(api.ID)
	if strings.Contains(string(r.DiffSummary), "updated:80") {
		t.Fatal("unexpected upstream at review")
	}
	updated := strings.Replace(string(api.Definition), "backend:80", "updated:80", 1)
	p.must(p.defs.Update(p.ctx, api.ID, api.Name, api.Description, json.RawMessage(updated), "modified"))
	_, err = p.svc.Deploy(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	targetHasUpdated := func() bool {
		snapshot, _, err := p.deps.DeploymentState(p.ctx, api.ID, p.env)
		p.must(err)
		return strings.Contains(string(snapshot), "updated:80")
	}
	if !targetHasUpdated() || p.served(api.ID)[gold.ID] != 1 {
		t.Fatal("target deployment did not change upstream alone")
	}
	_, runErr := p.promos.Execute(p.ctx, r.ID, p.admin)
	after := targetHasUpdated()
	t.Logf("plan revision %d, execute = %v, kept target upstream = %t", p.served(api.ID)[gold.ID], runErr, after)
	// Characterize the contract without imposing a choice on a change
	// outside the plans diff. In either case, check the stored outcome.
	result, err := p.promos.GetByID(p.ctx, r.ID)
	p.must(err)
	if errors.Is(runErr, ErrPromotionReviewStale) {
		if !after || result.Status != model.PromotionApproved {
			t.Error("stale review did not preserve the target and the approval")
		}
		return
	}
	p.must(runErr)
	if after || result.Status != model.PromotionDeployed {
		t.Error("successful promotion did not restore the approved snapshot")
	}
}

// A first plans promotion cannot itself make its target adhere. Show
// which request can execute when the target later adheres to the very
// same revision. Both refusals must preserve the approved request.
func TestReviewP1R4ObserveFirstPromotionLifecycle(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	gold := p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	_, err := p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	r := p.approved(api.ID)
	if d := p.reviewed(r); !d.TargetAbsent || d.Plans == nil || d.Plans.Mode.From != "none" {
		t.Fatalf("expected an undeployed target, got %+v", d)
	}
	checkApproved := func() {
		t.Helper()
		current, err := p.promos.GetByID(p.ctx, r.ID)
		p.must(err)
		if current.Status != model.PromotionApproved {
			t.Fatalf("request is %s", current.Status)
		}
	}
	_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
	t.Logf("no target deployment: %v", err)
	if !errors.Is(err, ErrPromotionPlans) {
		t.Fatal("a promotion must not activate plans")
	}
	checkApproved()
	target, _, err := p.deps.DeploymentState(p.ctx, api.ID, p.env)
	p.must(err)
	if target != nil {
		t.Fatal("refused promotion created a deployment")
	}
	_, err = p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	if p.served(api.ID)[gold.ID] != 1 {
		t.Fatal("expected revision 1 at target")
	}
	_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
	t.Logf("same request after adhesion to revision 1: %v", err)
	if !errors.Is(err, ErrPromotionReviewStale) {
		t.Fatal("original review was based on an absent target")
	}
	checkApproved()
	fresh := p.approved(api.ID)
	_, err = p.promos.Execute(p.ctx, fresh.ID, p.admin)
	t.Logf("new request after adhesion: %v", err)
	p.must(err)
}
