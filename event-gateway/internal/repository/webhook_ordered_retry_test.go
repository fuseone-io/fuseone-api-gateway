// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestOrderedManualRetryWaitsForInFlightDelivery(t *testing.T) {
	t.Run("keyed", func(t *testing.T) { orderedManualRetry(t, key("orders"), false) })
	t.Run("keyless", func(t *testing.T) { orderedManualRetry(t, nil, false) })
	t.Run("reclaimed", func(t *testing.T) { orderedManualRetry(t, key("orders"), true) })
}

// Delivery 1 failed for good. Delivery 2 is being posted when an operator
// retries 1. They must never run together, even if 2 changes senders.
func orderedManualRetry(t *testing.T, lane []byte, reclaim bool) {
	t.Helper()
	db := outboxDB(t)
	ctx := context.Background()
	repo := NewWebhookRepository(db, zap.NewNop())
	sub, api := newSub(t, db, true)
	enqueue(t, repo, sub, api, 1, lane)
	enqueue(t, repo, sub, api, 2, lane)
	take := func(offset string) OutboxDelivery {
		t.Helper()
		ds, err := repo.ClaimDue(ctx, 1, 2*time.Minute)
		if err != nil || len(ds) != 1 || string(ds[0].Payload) != `{"offset":`+offset+`}` {
			t.Fatalf("want offset %s, got %v, %v", offset, ds, err)
		}
		return ds[0]
	}
	first := take("1")
	if err := repo.MarkFailed(ctx, first, 503, "unavailable"); err != nil {
		t.Fatal(err)
	}
	second := take("2")

	// Same UPDATE as the backend's RetryDelivery, with 2 still in flight.
	tag, err := db.Exec(ctx, `UPDATE webhook_deliveries
		SET status = 'pending', attempts = 0, reason = NULL, next_retry_at = now(), completed_at = NULL
		WHERE id = $1 AND subscription_id = $2 AND status IN ('failed', 'skipped') AND payload IS NOT NULL`,
		first.ID, sub)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("retry: %v %v", tag, err)
	}
	enqueue(t, repo, sub, api, 3, lane)
	enqueue(t, repo, sub, api, 4, key("other"))
	got, ds := claimed(t, repo, 2*time.Minute)
	if len(got) != 1 || got[0] != `{"offset":4}` {
		t.Fatalf("while 2 is in flight only the other key can run, claimed %v", got)
	}
	if err := repo.MarkDelivered(ctx, ds[0], 204); err != nil {
		t.Fatal(err)
	}

	if reclaim {
		if _, err := db.Exec(ctx, "UPDATE webhook_deliveries SET next_retry_at=now() WHERE id=$1", second.ID); err != nil {
			t.Fatal(err)
		}
		old := second
		second = take("2")
		if err := repo.MarkDelivered(ctx, old, 200); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("stale sender: %v", err)
		}
		if err := repo.MarkRetry(ctx, second, 503, "unavailable", time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		second = take("2")
	}
	if err := repo.MarkDelivered(ctx, second, 204); err != nil {
		t.Fatal(err)
	}
	retried := take("1")
	if retried.ID != first.ID || retried.Attempts != 0 {
		t.Fatalf("wrong manual retry: %v", retried)
	}
	if err := repo.MarkSkipped(ctx, retried, "circuit_open"); err != nil {
		t.Fatal(err)
	}
	take("3")
}

// A manual retry that commits while two senders claim: each claim sees its
// own head of the lane. At most one delivery of the lane goes out, and the
// claim that lost the lane takes nothing instead of failing.
func TestOrderedClaimsRaceAManualRetry(t *testing.T) {
	db := outboxDB(t)
	ctx := context.Background()
	repo := NewWebhookRepository(db, zap.NewNop())
	sub, api := newSub(t, db, true)
	for round := 0; round < 100; round++ {
		lane := key(fmt.Sprintf("lane-%d", round))
		enqueue(t, repo, sub, api, 1, lane)
		enqueue(t, repo, sub, api, 2, lane)
		ds, err := repo.ClaimDue(ctx, 1, 2*time.Minute)
		if err != nil || len(ds) != 1 || string(ds[0].Payload) != `{"offset":1}` {
			t.Fatalf("round %d: first claim %v %v", round, ds, err)
		}
		if err := repo.MarkFailed(ctx, ds[0], 503, "unavailable"); err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		claims := make([][]OutboxDelivery, 2)
		errs := make([]error, 3)
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			_, errs[2] = db.Exec(ctx, `UPDATE webhook_deliveries
				SET status = 'pending', attempts = 0, reason = NULL, next_retry_at = now(), completed_at = NULL
				WHERE id = $1 AND status = 'failed'`, ds[0].ID)
		}()
		for i := range claims {
			go func() {
				defer wg.Done()
				<-start
				claims[i], errs[i] = repo.ClaimDue(ctx, 1, 2*time.Minute)
			}()
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d: call %d: %v", round, i, err)
			}
		}
		if n := len(claims[0]) + len(claims[1]); n > 1 {
			t.Fatalf("round %d: %d deliveries of one lane out together: %v", round, n, claims)
		}
		// Finish the lane so the next round starts clean.
		for {
			ds, err := repo.ClaimDue(ctx, 10, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range append(append([]OutboxDelivery{}, claims[0]...), claims[1]...) {
				ds = append(ds, d)
			}
			claims[0], claims[1] = nil, nil
			if len(ds) == 0 {
				break
			}
			for _, d := range ds {
				if err := repo.MarkDelivered(ctx, d, 204); err != nil && !errors.Is(err, ErrLeaseLost) {
					t.Fatal(err)
				}
			}
		}
	}
}
