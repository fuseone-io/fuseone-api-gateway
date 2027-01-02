// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/model"
)

// Pause a normal ClosePlan after the plan row lock, before its status trigger.
// The barrier only orders the two calls. Release it before either finishes.
func TestReviewP1R3WindowAndClose(t *testing.T) {
	f := newAdhesionFixture(t, false)
	api := f.api("[]")
	gold := f.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	_, err := f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin)
	f.must(err)
	before, err := f.plans.GetPlan(f.ctx, gold.ID)
	f.must(err)
	_, err = f.pool.Exec(f.ctx, `CREATE FUNCTION pause_close_r3() RETURNS trigger LANGUAGE plpgsql AS $$
    BEGIN PERFORM pg_advisory_xact_lock(376301); RETURN NEW; END $$;
    CREATE TRIGGER pause_close_r3 BEFORE UPDATE OF status ON plans FOR EACH ROW
      WHEN (NEW.status='closed') EXECUTE FUNCTION pause_close_r3()`)
	f.must(err)
	gate, err := f.pool.Begin(f.ctx)
	f.must(err)
	defer func() { _ = gate.Rollback(f.ctx) }()
	_, err = gate.Exec(f.ctx, "SELECT pg_advisory_xact_lock(376301)")
	f.must(err)
	ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	defer cancel()
	waiting := func(n int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for f.scalar(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) < n {
			if time.Now().After(deadline) {
				t.Fatalf("fewer than %d calls waiting", n)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	closed, adhered := make(chan error, 1), make(chan error, 1)
	go func() { _, _, err := f.plans.ClosePlan(ctx, gold.ID, before.Version); closed <- err }()
	waiting(1)
	go func() {
		_, _, err := f.svc.AdhereChecked(ctx, api.ID, f.env, &f.admin, PlansActivation{Allowed: true, Confirmed: true, OfflineWindow: 15 * time.Minute})
		adhered <- err
	}()
	waiting(2)
	f.must(gate.Commit(f.ctx))
	c, a := <-closed, <-adhered
	t.Logf("close = %v, adhesion with window = %v", c, a)
	if c != nil || a != nil {
		t.Fatal("a close followed by activation must finish without a deadlock")
	}
	if _, ok := f.served(api.ID)[gold.ID]; ok {
		t.Fatal("closed plan served")
	}
}

// A new promotion must show the approver what it carries even if its
// destination has never been deployed. It can become executable later.
func TestReviewP1R3FirstPromotionShowsPlans(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	gold := p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	_, err := p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	r := p.approved(api.ID)
	t.Logf("review diff = %q, promoted revision = %d", r.DiffSummary, p.slots(r.ID, "promoted")[gold.ID])
	var review struct{ Plans *planDiff }
	if len(r.DiffSummary) > 0 {
		p.must(json.Unmarshal(r.DiffSummary, &review))
	}
	if review.Plans == nil || len(review.Plans.Revisions) == 0 {
		t.Error("no plan information at the first promotion review")
	}
	p.revise(gold.ID, "200")
	_, err = p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	before := p.served(api.ID)[gold.ID]
	if before != 2 {
		t.Fatalf("target setup: %d", before)
	}
	_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
	after := p.served(api.ID)[gold.ID]
	t.Logf("after target adhesion, execute = %v, target revision %d -> %d", err, before, after)
	if err == nil && after != before && review.Plans == nil {
		t.Error("promotion changed plans without ever showing the approver a plan diff")
	}
}

// Positive control: both the promotion and its rollback must invalidate
// earlier reads, even if applying the rollback returns the original pairs.
func TestReviewP1R3PromotionAndRollbackAdvanceVersions(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	gold := p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	_, err := p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	p.revise(gold.ID, "200")
	_, err = p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	version := func(want int) int64 {
		t.Helper()
		plan, err := p.plans.GetServedPlan(p.ctx, gold.ID)
		p.must(err)
		for _, d := range *plan.Deployments {
			if d.EnvironmentID == p.env && int(d.Revision) == want {
				return plan.Version
			}
		}
		t.Fatalf("missing target revision %d", want)
		return 0
	}
	r := p.approved(api.ID)
	a := version(1)
	_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
	p.must(err)
	b := version(2)
	_, err = p.promos.Rollback(p.ctx, r.ID, p.admin)
	p.must(err)
	c := version(1)
	t.Logf("revisions 1 -> 2 -> 1, versions %d -> %d -> %d", a, b, c)
	if !(a < b && b < c) {
		t.Error("stale version after promotion or rollback")
	}
}
