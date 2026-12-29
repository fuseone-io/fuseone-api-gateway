// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// While a retry holds the row lock, the janitor can still see the old,
// completed row. It must not delete the delivery after the retry commits.
func TestPurgeKeepsConcurrentManualRetry(t *testing.T) {
	db := outboxDB(t)
	sub, api := newSub(t, db, false)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	repo := NewWebhookRepository(db, zap.NewNop())
	enqueue(t, repo, sub, api, 17, nil)
	var id uuid.UUID
	if err := db.QueryRow(ctx, `UPDATE webhook_deliveries SET status='failed',completed_at=now()-interval '8 days', next_retry_at=NULL RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	// Keep the backend's RetryDelivery update uncommitted during selection.
	tag, err := tx.Exec(ctx, `UPDATE webhook_deliveries SET status='pending', attempts=0, reason=NULL, next_retry_at=now(), completed_at=NULL
   WHERE id=$1 AND subscription_id=$2 AND status IN ('failed','skipped') AND payload IS NOT NULL`, id, sub)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("retry: %v %v", tag, err)
	}
	done := make(chan error, 1)
	go func() { _, err := repo.PurgeCompleted(ctx, time.Now().Add(-7*24*time.Hour), 1000); done <- err }()
wait:
	for {
		select {
		case err := <-done: // SKIP LOCKED can finish before the retry commits.
			if err != nil {
				t.Fatal(err)
			}
			done = nil
			break wait
		case <-time.After(10 * time.Millisecond):
			var waiting bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				break wait
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if done != nil {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	var pending bool
	if err := db.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM webhook_deliveries WHERE id=$1 AND status='pending')", id).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if !pending {
		t.Fatal("purge deleted the pending delivery after the retry committed")
	}
	ds, err := repo.ClaimDue(ctx, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 1 || ds[0].ID != id {
		t.Fatalf("manual retry committed but no longer claimable: %v", ds)
	}
}

// A late report from the first worker must not replace the final result
// from the worker that reclaimed the delivery after lease expiry.
func TestExpiredClaimCannotOverwriteSuccess(t *testing.T) {
	testExpiredClaim(t, true)
}

func TestExpiredClaimCannotFinishAnotherWorkersDelivery(t *testing.T) {
	testExpiredClaim(t, false)
}

func testExpiredClaim(t *testing.T, finishSecond bool) {
	t.Helper()
	db := outboxDB(t)
	sub, api := newSub(t, db, false)
	ctx := context.Background()
	repo := NewWebhookRepository(db, zap.NewNop())
	enqueue(t, repo, sub, api, 17, nil)
	claim := func() OutboxDelivery {
		t.Helper()
		ds, err := repo.ClaimDue(ctx, 1, 2*time.Minute)
		if err != nil || len(ds) != 1 {
			t.Fatalf("claim: %v %v", ds, err)
		}
		return ds[0]
	}
	a := claim()
	// Advance the lease without sleeping two minutes.
	if _, err := db.Exec(ctx, `UPDATE webhook_deliveries SET next_retry_at=now()-interval '1 second' WHERE id=$1`, a.ID); err != nil {
		t.Fatal(err)
	}
	b := claim()
	if a.ID != b.ID {
		t.Fatal("different deliveries")
	}
	if finishSecond {
		if err := repo.MarkDelivered(ctx, b, 204); err != nil {
			t.Fatal(err)
		}
	}
	// The earlier worker resumes after the delivery changed hands.
	_ = repo.MarkFailed(ctx, a, 503, "late result")
	var status string
	var code, attempts int
	if err := db.QueryRow(ctx, "SELECT status,coalesce(last_status_code,0),attempts FROM webhook_deliveries WHERE id=$1", a.ID).Scan(&status, &code, &attempts); err != nil {
		t.Fatal(err)
	}
	if !finishSecond {
		if status != "pending" || code != 0 || attempts != 0 {
			t.Errorf("late report ended another worker's claim: status=%s code=%d attempts=%d", status, code, attempts)
		}
		return
	}
	if status != "success" || code != 204 || attempts != 1 {
		t.Errorf("late acknowledgement overwrote success: status=%s code=%d attempts=%d", status, code, attempts)
	}
}

// A sender whose lease ran out, but whose delivery no other sender took,
// still records its result: the endpoint does not get the message again.
func TestLateReportWithoutTakeoverIsRecorded(t *testing.T) {
	db := outboxDB(t)
	sub, api := newSub(t, db, false)
	ctx := context.Background()
	repo := NewWebhookRepository(db, zap.NewNop())
	enqueue(t, repo, sub, api, 17, nil)
	ds, err := repo.ClaimDue(ctx, 1, time.Millisecond)
	if err != nil || len(ds) != 1 {
		t.Fatalf("claim: %v %v", ds, err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := repo.MarkDelivered(ctx, ds[0], 204); err != nil {
		t.Fatalf("late report of an untaken delivery refused: %v", err)
	}
	var status string
	if err := db.QueryRow(ctx, "SELECT status FROM webhook_deliveries WHERE id=$1", ds[0].ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "success" {
		t.Fatalf("status %s, want success", status)
	}
	if err := repo.MarkFailed(ctx, ds[0], 503, "again"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("a second report on a finished delivery: %v, want ErrLeaseLost", err)
	}
}
