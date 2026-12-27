// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/model"
)

func review156Setup(t *testing.T) (promotionFixture, *model.PromotionRequest) {
	t.Helper()
	f, p := newPromotionFixture(t)
	f.deployTarget(t, laterNode(f.originalDefinition(t)))
	if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
		t.Fatal(err)
	}
	return f, f.get(t, p)
}

func TestReview156LegacyDeployClearsMarker(t *testing.T) {
	f, p := review156Setup(t)
	// Use the old writer's ON CONFLICT clause. Even a redeploy of the same
	// definition supersedes the promotion.
	_, err := f.pool.Exec(f.ctx, `INSERT INTO api_deployments (api_definition_id, environment_id, service_id, route_ids, sync_status, deployed_at, deployed_by, definition_snapshot)
 SELECT api_definition_id,environment_id,service_id,route_ids,'synced',NOW(),deployed_by,definition_snapshot FROM api_deployments WHERE api_definition_id=$1 AND environment_id=$2
 ON CONFLICT (api_definition_id,environment_id) DO UPDATE SET
 service_id=EXCLUDED.service_id,route_ids=EXCLUDED.route_ids,sync_status=EXCLUDED.sync_status,
 deployed_at=EXCLUDED.deployed_at,deployed_by=EXCLUDED.deployed_by,definition_snapshot=EXCLUDED.definition_snapshot,updated_at=NOW()`, f.api.ID, f.dst)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.promotions.Rollback(f.ctx, p.ID, f.user)
	if !errors.Is(err, ErrRollbackUnavailable) || f.targetNode(t) != "approved:80" {
		t.Fatalf("old writer followed by rollback: err=%v, target=%s", err, f.targetNode(t))
	}
}

func TestReview156RollbackDoesNotSyncDraft(t *testing.T) {
	f, p := review156Setup(t)
	// The user restored the same JSON in the editor without deploying.
	f.edit(t, func(string) string { return string(p.TargetPreviousSnapshot) })
	before, err := f.defs.GetByID(f.ctx, f.api.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.promotions.Rollback(f.ctx, p.ID, f.user); err != nil {
		t.Fatal(err)
	}
	after, err := f.defs.GetByID(f.ctx, f.api.ID)
	if err != nil {
		t.Fatal(err)
	}
	if before.SyncStatus != after.SyncStatus || !before.UpdatedAt.Equal(after.UpdatedAt) || string(before.Definition) != string(after.Definition) {
		t.Fatalf("rollback changed editable API: %s -> %s, updated_at changed=%t", before.SyncStatus, after.SyncStatus, !before.UpdatedAt.Equal(after.UpdatedAt))
	}
}

func TestReview156LateReviewCannotReopen(t *testing.T) {
	f, p := review156Setup(t)
	// The last statement of a second Review that already saw pending.
	err := f.promotions.promoRepo.SetReviewed(f.ctx, p.ID, model.PromotionApproved, f.user, "late")
	if err == nil || f.get(t, p).Status != model.PromotionDeployed {
		t.Fatalf("late review err=%v, status=%s", err, f.get(t, p).Status)
	}
}

func TestReview156CancellationAfterCommit(t *testing.T) {
	f, p := review156Setup(t)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.apis.OnDeployed(func(context.Context, uuid.UUID) { cancel() })
	got, err := f.promotions.Rollback(ctx, p.ID, f.user)
	if stored := f.get(t, p); stored.Status != model.PromotionRolledBack {
		t.Fatalf("control: status=%s", stored.Status)
	}
	if err != nil || got == nil || got.Status != model.PromotionRolledBack {
		t.Fatalf("committed rollback reported an error: %v", err)
	}
}

func TestReview156ConcurrentRollback(t *testing.T) {
	f, p := review156Setup(t)
	errorsCh := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() { _, err := f.promotions.Rollback(f.ctx, p.ID, f.user); errorsCh <- err }()
	}
	n := 0
	for i := 0; i < 4; i++ {
		if err := <-errorsCh; err == nil {
			n++
		} else if !errors.Is(err, ErrRollbackUnavailable) {
			t.Fatal(err)
		}
	}
	if n != 1 || f.targetNode(t) != "later:80" {
		t.Fatalf("rollback successes=%d", n)
	}
}

func TestReview156FailedRollbackDoesNotCommit(t *testing.T) {
	f, p := review156Setup(t)
	_, err := f.pool.Exec(f.ctx, `ALTER TABLE promotion_requests ADD CONSTRAINT refuse_rollback CHECK(status <> 'rolled_back')`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.promotions.Rollback(f.ctx, p.ID, f.user); err == nil {
		t.Fatal("rollback should fail")
	}
	d, err := f.deps.GetByAPIAndEnv(f.ctx, f.api.ID, f.dst)
	if err != nil || d == nil || d.PromotionRequestID == nil || *d.PromotionRequestID != p.ID || f.get(t, p).Status != model.PromotionDeployed || f.targetNode(t) != "approved:80" {
		t.Fatal("rollback leaked on failure")
	}
}
