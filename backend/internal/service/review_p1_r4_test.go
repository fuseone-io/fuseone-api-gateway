// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// Hold an application until subscription creation and environment removal
// overlap. Release the barrier before observing the result. Either operation
// may lose the race, but neither should fail with a database deadlock.
func TestReviewP1R4EnvironmentRemovalAndSubscription(t *testing.T) {
	f := newAdhesionFixture(t, true)
	api := f.api("[]")
	plan := f.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	_, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin)
	f.must(err)
	app, err := f.plans.CreateApplication(f.ctx, f.admin, ApplicationInput{Slug: "shop", Name: "Shop", Owner: f.admin})
	f.must(err)
	ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	defer cancel()
	gate, err := f.pool.Begin(ctx)
	f.must(err)
	defer func() { _ = gate.Rollback(f.ctx) }()
	_, err = gate.Exec(ctx, "SELECT id FROM applications WHERE id=$1 FOR UPDATE", app.ID)
	f.must(err)
	waiting := func(n int) {
		t.Helper()
		until := time.Now().Add(5 * time.Second)
		for f.scalar(`SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`) < n {
			if time.Now().After(until) {
				t.Fatalf("fewer than %d writers waiting", n)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	subscribed, removed := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := f.plans.RequestSubscription(ctx, f.admin, SubscriptionRequest{Plan: plan.ID, Application: app.ID, Environment: f.env})
		subscribed <- err
	}()
	waiting(1)
	go func() { removed <- repository.NewEnvironmentRepository(f.pool).Delete(ctx, f.env) }()
	waiting(2)
	f.must(gate.Commit(ctx))
	subErr, delErr := <-subscribed, <-removed
	t.Logf("subscription = %v, deletion = %v", subErr, delErr)
	for _, err := range []error{subErr, delErr} {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "40P01" {
			t.Fatal("deadlock between subscription and environment deletion")
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	}
	f.must(delErr)
	if f.scalar("SELECT count(*) FROM plan_subscriptions WHERE environment_id=$1", f.env) != 0 {
		t.Error("subscriptions outlived their environment")
	}
	if subErr != nil {
		var state *repository.PlanStateError
		if !errors.As(subErr, &state) && !errors.Is(subErr, repository.ErrEnvironmentNotFound) && !errors.Is(subErr, repository.ErrPlanNotFound) {
			t.Errorf("unexpected subscription error: %v", subErr)
		}
	}
}

// A closed plan's historical pair in the source must not be presented
// as an addition at the destination when the review is created.
func TestReviewP1R4ClosedPlanIsNotPromisedAsAdded(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	_, err := p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	gold := p.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	live := p.plan(api.ID, "silver", model.PlanSecurityAPIKey, false)
	_, err = p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	current, err := p.plans.GetServedPlan(p.ctx, gold.ID)
	p.must(err)
	_, _, err = p.plans.ClosePlan(p.ctx, gold.ID, current.Version)
	p.must(err)
	current, err = p.plans.GetServedPlan(p.ctx, gold.ID)
	p.must(err)
	if len(*current.Deployments) != 0 {
		t.Fatal("closed plan still shown as serving")
	}
	r := p.approved(api.ID)
	diff := p.reviewed(r)
	if diff.Plans == nil {
		t.Fatal("missing live plan in review")
	}
	additions := map[string]int{}
	for _, v := range diff.Plans.Revisions {
		if v.To != nil {
			additions[v.PlanID.String()] = *v.To
		}
	}
	_, err = p.promos.Execute(p.ctx, r.ID, p.admin)
	p.must(err)
	served := p.served(api.ID)
	t.Logf("gold closed before request, review additions: gold=%d silver=%d, served: gold=%d silver=%d", additions[gold.ID.String()], additions[live.ID.String()], served[gold.ID], served[live.ID])
	if additions[live.ID.String()] != 1 || served[live.ID] != 1 || served[gold.ID] != 0 {
		t.Fatal("wrong control or target")
	}
	if additions[gold.ID.String()] != 0 {
		t.Error("review lists a closed plan as an addition")
	}
}
