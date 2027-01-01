// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"errors"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// A deployment that starts serving a plan while the plan is being closed
// neither deadlocks with the close nor lets it pass on the version seen
// before: the close waits, then finds the plan changed.
func TestACloseRacingADeploymentWaitsAndSeesTheNewVersion(t *testing.T) {
	f := newAdhesionFixture(t, true)
	api := f.api(`[]`)
	gold := f.plan(api.ID, "gold", model.PlanSecurityAPIKey, true)
	if _, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	gold, err := f.plans.PublishPlan(f.ctx, f.admin, gold.ID, gold.Version)
	f.must(err)
	seen, err := f.plans.GetPlan(f.ctx, gold.ID)
	f.must(err)

	// Another writer holds the environment's access generation: the
	// redeployment that starts serving the plan, then the close, queue
	// behind it.
	tx, err := f.pool.Begin(f.ctx)
	f.must(err)
	defer func() { _ = tx.Rollback(f.ctx) }()
	_, err = tx.Exec(f.ctx, `SELECT plan_access_advance(ARRAY[$1::uuid])`, f.env)
	f.must(err)
	waiting := func(n int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for f.scalar(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) < n {
			if time.Now().After(deadline) {
				t.Fatalf("fewer than %d writers waiting", n)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	deployed := make(chan error, 1)
	go func() {
		_, err := f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin)
		deployed <- err
	}()
	waiting(1)
	closed := make(chan error, 1)
	go func() {
		_, _, err := f.plans.ClosePlan(f.ctx, gold.ID, seen.Version)
		closed <- err
	}()
	waiting(2)
	f.must(tx.Commit(f.ctx))

	for _, c := range []struct {
		name string
		ch   chan error
		want error
	}{{"deployment", deployed, nil}, {"close", closed, repository.ErrPlanVersion}} {
		select {
		case err := <-c.ch:
			if !errors.Is(err, c.want) {
				t.Fatalf("%s: %v, want %v", c.name, err, c.want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the %s never finished", c.name)
		}
	}
	if now, _ := f.plans.GetPlan(f.ctx, gold.ID); now.Status != model.PlanPublished || now.Version == seen.Version {
		t.Fatalf("plan %s at version %d, seen %d", now.Status, now.Version, seen.Version)
	}
	if got := f.served(api.ID); got[gold.ID] != 1 {
		t.Fatalf("served %v", got)
	}
}
