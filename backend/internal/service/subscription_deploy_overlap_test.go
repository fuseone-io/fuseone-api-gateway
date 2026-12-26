// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/google/uuid"
)

// The deployment trigger has run but the deployment isn't visible yet.
// Either serialize the operations, or leave enough work for the worker.
func TestReviewFirstDeploymentOverlapsSubscription(t *testing.T) {
	s := newSubSetup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	api := s.api(t)
	var user uuid.UUID
	if err := s.pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "INSERT INTO api_deployments (api_definition_id,environment_id,sync_status) VALUES ($1,$2,'synced')", api, s.staging); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		sub, err := s.svc.Create(ctx, &model.CreateSubscriptionRequest{ConsumerUsername: "alice", ApiDefinitionID: api, PlanID: "gold"}, user)
		if err == nil {
			_, err = s.svc.Approve(ctx, sub.ID, user)
		}
		done <- err
	}()
	// Wait for approval or for the subscription to wait on our deployment.
	completed := false
	for !completed {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			completed = true
		case <-time.After(5 * time.Millisecond):
			var blocked bool
			if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
                WHERE datname=current_database() AND $1::int=ANY(pg_blocking_pids(pid)))`, int(tx.Conn().PgConn().PID())).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked {
				goto commit
			}
		}
	}
commit:
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if !completed {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if err := s.svc.ProvisionAPI(ctx, api); err != nil {
		t.Fatal(err)
	}
	if err := s.svc.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if old, current := s.defAdmin.group("alice"), s.stg.group("alice"); old != nil || current != "gold" {
		t.Fatalf("default=%v staging=%v after overlapping commits and worker, want nil and gold", old, current)
	}
}
