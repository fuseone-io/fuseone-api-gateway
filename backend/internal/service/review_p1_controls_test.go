// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"testing"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/google/uuid"
)

func TestReviewP1IdenticalPlanUpserts(t *testing.T) {
	f := newAdhesionFixture(t, true)
	api := f.api("[]")
	type result struct {
		id               uuid.UUID
		created, changed bool
		err              error
	}
	in := PlanUpsert{Slug: "gold", Name: "Gold", Security: model.PlanSecurityAPIKey}
	start := make(chan struct{})
	done := make(chan result, 8)
	for range cap(done) {
		go func() {
			<-start
			p, created, changed, err := f.plans.UpsertPlan(f.ctx, f.admin, api.ID, in, nil)
			var id uuid.UUID
			if p != nil {
				id = p.ID
			}
			done <- result{id, created, changed, err}
		}()
	}
	close(start)
	var writes, creates int
	ids := map[uuid.UUID]bool{}
	for range cap(done) {
		r := <-done
		if r.err != nil {
			t.Error(r.err)
		}
		ids[r.id] = true
		if r.created {
			creates++
		}
		if r.changed {
			writes++
		}
	}
	if creates != 1 || writes != 1 || len(ids) != 1 || ids[uuid.Nil] {
		t.Fatalf("creates %d writes %d different IDs %d", creates, writes, len(ids))
	}
}

func TestReviewP1ConcurrentAdhesions(t *testing.T) {
	f := newAdhesionFixture(t, true)
	first := f.api("[]")
	second := &model.ApiDefinition{Name: "invoices", SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: []byte(`{"name":"invoices","context_path":"/invoices","endpoint":{"nodes":{"backend:80":1}},"flows":[{"id":"f1","name":"list","entrypoint":{"uri":"/list","methods":["GET"]},"policies":[]}]}`)}
	f.must(f.defs.Create(f.ctx, second))
	type result struct {
		activated bool
		err       error
	}
	start := make(chan struct{})
	done := make(chan result, 2)
	for _, id := range []uuid.UUID{first.ID, second.ID} {
		go func() {
			<-start
			_, activated, err := f.svc.AdhereChecked(f.ctx, id, f.env, &f.admin, PlansActivation{Allowed: true, Confirmed: true})
			done <- result{activated, err}
		}()
	}
	close(start)
	activations := 0
	for range 2 {
		r := <-done
		if r.err != nil {
			t.Error(r.err)
		}
		if r.activated {
			activations++
		}
	}
	if activations != 1 || !f.adhered(first.ID) || !f.adhered(second.ID) {
		t.Fatalf("expected two adhesions and a single activation, got %d activations", activations)
	}
}
