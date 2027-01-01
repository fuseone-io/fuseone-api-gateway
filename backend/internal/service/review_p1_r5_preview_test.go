// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/model"
)

// A preview requested before adhesion must still require a new request
// when an interrupted removal leaves the API adhered but no longer deployed.
func TestReviewP1R5PreviewAfterInterruptedCleanup(t *testing.T) {
	p := newPlanPromotionFixture(t)
	api := p.api("[]")
	_, err := p.svc.Adhere(p.ctx, api.ID, p.src, &p.admin)
	p.must(err)
	preview := p.approved(api.ID)
	if d := p.reviewed(preview); !d.TargetAbsent || d.PlansRefusal != "adhere_target" {
		t.Fatalf("review: %+v", d)
	}
	_, err = p.promos.Execute(p.ctx, preview.ID, p.admin)
	if !errors.Is(err, ErrPromotionPlans) {
		t.Fatalf("before adhesion: %v", err)
	}
	_, err = p.svc.Adhere(p.ctx, api.ID, p.env, &p.admin)
	p.must(err)
	_, err = p.promos.Execute(p.ctx, preview.ID, p.admin)
	if !errors.Is(err, ErrPromotionReviewStale) && !errors.Is(err, ErrPromotionPlans) {
		t.Fatalf("after adhesion: %v", err)
	}

	// Delete cleans one environment per transaction, newest first. Pause
	// the source, cancel after the target is cleaned, then release it.
	deployments, err := p.deps.ListByAPI(p.ctx, api.ID)
	p.must(err)
	if len(deployments) != 2 || deployments[0].EnvironmentID != p.env {
		t.Fatal("expected the target to be cleaned first")
	}
	gate, err := p.pool.Begin(p.ctx)
	p.must(err)
	defer func() { _ = gate.Rollback(p.ctx) }()
	_, err = gate.Exec(p.ctx, "SELECT id FROM environments WHERE id=$1 FOR UPDATE", p.src)
	p.must(err)
	ctx, cancel := context.WithTimeout(p.ctx, 8*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.svc.Delete(ctx, api.ID) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		dest, err := p.deps.GetByAPIAndEnv(p.ctx, api.ID, p.env)
		p.must(err)
		if dest == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("target was not cleaned")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	interrupted := <-done
	p.must(gate.Rollback(p.ctx))
	if interrupted == nil || !p.adhered(api.ID) {
		t.Fatalf("expected a partial cleanup, got %v", interrupted)
	}
	source, err := p.deps.GetByAPIAndEnv(p.ctx, api.ID, p.src)
	p.must(err)
	if source == nil {
		t.Fatal("lost source deployment")
	}
	_, runErr := p.promos.Execute(p.ctx, preview.ID, p.admin)
	after, err := p.deps.GetByAPIAndEnv(p.ctx, api.ID, p.env)
	p.must(err)
	current, err := p.promos.GetByID(p.ctx, preview.ID)
	p.must(err)
	t.Logf("preview=adhere_target, after interrupted cleanup: execute=%v, target deployed=%t, status=%s", runErr, after != nil, current.Status)
	if (!errors.Is(runErr, ErrPromotionPlans) && !errors.Is(runErr, ErrPromotionReviewStale)) || after != nil || current.Status != model.PromotionApproved {
		t.Error("preview must remain a preview until a fresh review")
	}
}
