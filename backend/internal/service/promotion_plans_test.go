// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// planPromotionFixture is an adhesion fixture with a second environment, the
// source, and the promotion service between them.
type planPromotionFixture struct {
	*adhesionFixture
	src    uuid.UUID
	from   *adhesionFixture
	promos *PromotionService
}

func newPlanPromotionFixture(t *testing.T) *planPromotionFixture {
	f := newAdhesionFixture(t, true)
	src := testdb.Env(t, f.pool, "source")
	f.must(f.plans.AcceptOfflineWindow(f.ctx, f.admin, src, 15*time.Minute))
	from := *f
	from.env = src
	return &planPromotionFixture{adhesionFixture: f, src: src, from: &from,
		promos: NewPromotionService(repository.NewPromotionRequestRepository(f.pool), f.deps, f.defs, f.svc, zap.NewNop())}
}

// approved creates and approves the promotion of api from the source.
func (p *planPromotionFixture) approved(api uuid.UUID) *model.PromotionRequest {
	p.t.Helper()
	r, err := p.promos.Create(p.ctx, &model.CreatePromotionRequest{ApiDefinitionID: api, SourceEnvID: p.src, TargetEnvID: p.env}, p.admin)
	p.must(err)
	r, err = p.promos.Review(p.ctx, r.ID, "approve", p.admin, "ok")
	p.must(err)
	return r
}

func (p *planPromotionFixture) revise(plan uuid.UUID, count string) {
	p.t.Helper()
	cur, err := p.plans.GetPlan(p.ctx, plan)
	p.must(err)
	cur, err = p.plans.UpdateDraft(p.ctx, plan, cur.Version, []byte(`{"flows":[{"id":"q","request":[`+
		`{"id":"q1","name":"limit-count","config":{"count":`+count+`,"time_window":60}}]}]}`))
	p.must(err)
	_, _, err = p.plans.FreezeRevision(p.ctx, p.admin, plan, cur.Version)
	p.must(err)
}

func (p *planPromotionFixture) slots(promotion uuid.UUID, slot string) map[uuid.UUID]int {
	p.t.Helper()
	rows, err := p.pool.Query(p.ctx, `SELECT plan_id, revision FROM promotion_plan_revisions
		WHERE promotion_request_id = $1 AND slot = $2`, promotion, slot)
	p.must(err)
	defer rows.Close()
	out := map[uuid.UUID]int{}
	for rows.Next() {
		var id uuid.UUID
		var rev int
		p.must(rows.Scan(&id, &rev))
		out[id] = rev
	}
	p.must(rows.Err())
	return out
}

func sameServed(got, want map[uuid.UUID]int) bool {
	if len(got) != len(want) {
		return false
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

// The promotion records what it carries and what the target held, and
// the approver sees the plan revisions that change.
func TestAPromotionRecordsBothSlotsAndShowsThePlanChanges(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	gold := p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	_, err := p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	p.revise(gold.ID, "200")
	_, err = p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)

	r := p.approved(api.ID)
	if got := p.slots(r.ID, "promoted"); !sameServed(got, map[uuid.UUID]int{gold.ID: 2}) {
		t.Errorf("promoted slot %v, want gold v2", got)
	}
	var diff struct {
		Plans *struct {
			Mode      struct{ From, To string }
			Revisions []struct {
				PlanID   uuid.UUID `json:"plan_id"`
				From, To *int
			}
		}
	}
	p.must(json.Unmarshal(r.DiffSummary, &diff))
	if diff.Plans == nil || len(diff.Plans.Revisions) != 1 || diff.Plans.Revisions[0].PlanID != gold.ID ||
		*diff.Plans.Revisions[0].From != 1 || *diff.Plans.Revisions[0].To != 2 {
		t.Errorf("the approver does not see gold v1 → v2: %s", r.DiffSummary)
	}
	if diff.Plans != nil && (diff.Plans.Mode.From != "plans" || diff.Plans.Mode.To != "plans") {
		t.Errorf("mode %+v", diff.Plans.Mode)
	}

	_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
	p.must(err)
	if got := p.slots(r.ID, "target_previous"); !sameServed(got, map[uuid.UUID]int{gold.ID: 1}) {
		t.Errorf("target_previous slot %v, want gold v1", got)
	}
}

// A source serving no plan promotes no plan: an empty set is not "the
// latest revisions". The rollback gives the target its plans back.
func TestAPromotionOfZeroPlansServesZeroPlans(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	_, err := p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	gold := p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	_, err = p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	if !sameServed(p.served(api.ID), map[uuid.UUID]int{gold.ID: 1}) || len(p.from.served(api.ID)) != 0 {
		t.Fatal("wrong initial deployments")
	}

	r := p.approved(api.ID)
	_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
	p.must(err)
	if got := p.served(api.ID); len(got) != 0 {
		t.Errorf("promotion of zero plans served %v", got)
	}
	_, err = p.promos.Rollback(p.ctx, r.ID, p.admin)
	p.must(err)
	if got := p.served(api.ID); !sameServed(got, map[uuid.UUID]int{gold.ID: 1}) {
		t.Errorf("rollback served %v, want gold v1", got)
	}
}

// A plan closed while the promotion waited stays closed in the target.
func TestAPlanClosedDuringTheApprovalStaysClosed(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	gold := p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	silver := p.plan(api.ID, "silver", model.PlanSecurityAPIKey, false)
	_, err := p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	_, err = p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	r := p.approved(api.ID)

	cur, err := p.plans.GetPlan(p.ctx, silver.ID)
	p.must(err)
	_, _, err = p.plans.ClosePlan(p.ctx, silver.ID, cur.Version)
	p.must(err)
	_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
	p.must(err)
	if got := p.served(api.ID); !sameServed(got, map[uuid.UUID]int{gold.ID: 1}) {
		t.Errorf("served %v, want gold v1 alone", got)
	}
}

// A promotion neither adheres the target nor takes it back to legacy, and
// one that did not record the source's plans is not deployed where the
// API adhered.
func TestAPromotionNeverChangesTheTargetsMode(t *testing.T) {
	refused := func(t *testing.T, p *planPromotionFixture, r *model.PromotionRequest, api uuid.UUID, mode string) {
		t.Helper()
		_, err := p.promos.Execute(p.ctx, r.ID, p.admin)
		if !errors.Is(err, ErrPromotionPlans) {
			t.Fatalf("executed: %v", err)
		}
		if got := p.mode(api); got != mode {
			t.Errorf("target mode %s, want %s", got, mode)
		}
	}

	t.Run("adhered source, legacy target", func(t *testing.T) {
		p := newPlanPromotionFixture(t)
		api := p.api("[]")
		p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
		_, err := p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
		p.must(err)
		_, err = p.svc.Deploy(p.ctx, api.ID, p.env, &p.admin)
		p.must(err)
		refused(t, p, p.approved(api.ID), api.ID, model.AuthModeLegacy)
		if p.adhered(api.ID) {
			t.Error("the promotion adhered the target")
		}
	})
	t.Run("legacy source, adhered target", func(t *testing.T) {
		p := newPlanPromotionFixture(t)
		api := p.api("[]")
		p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
		_, err := p.svc.Deploy(p.ctx, api.ID, p.src, &p.admin)
		p.must(err)
		_, err = p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
		p.must(err)
		refused(t, p, p.approved(api.ID), api.ID, model.AuthModePlans)
	})
	t.Run("a promotion that recorded no plans, adhered target", func(t *testing.T) {
		p := newPlanPromotionFixture(t)
		api := p.api("[]")
		p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
		_, err := p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
		p.must(err)
		_, err = p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
		p.must(err)
		r := p.approved(api.ID)
		// As a promotion requested before it recorded plans.
		_, err = p.pool.Exec(p.ctx, `UPDATE promotion_requests SET promoted_auth_mode = NULL, promoted_plan_settings = NULL WHERE id = $1`, r.ID)
		p.must(err)
		_, err = p.pool.Exec(p.ctx, `DELETE FROM promotion_plan_revisions WHERE promotion_request_id = $1`, r.ID)
		p.must(err)
		refused(t, p, r, api.ID, model.AuthModePlans)
	})
}

// The target adhered after a promotion was deployed there: rolling it
// back would take the target back to before the adhesion.
func TestARollbackToBeforeTheAdhesionIsRefused(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	_, err := p.svc.Deploy(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	_, err = p.svc.Deploy(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	r := p.approved(api.ID)
	_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
	p.must(err)
	_, err = p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	if _, err := p.promos.Rollback(p.ctx, r.ID, p.admin); !errors.Is(err, ErrRollbackUnavailable) {
		t.Fatalf("rolled back: %v", err)
	}
	if p.mode(api.ID) != model.AuthModePlans || !p.adhered(api.ID) {
		t.Error("the target left plans")
	}
}
