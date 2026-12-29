// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// outboxDB is a pool on a schema of its own with the webhook tables, as
// the backend's migrations leave them.
func outboxDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	name := fmt.Sprintf("egoutbox_%d", rand.Int64())
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+name+" CASCADE") })
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = name
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if _, err := db.Exec(ctx, `
		CREATE TABLE webhook_subscriptions (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			event_api_id UUID NOT NULL,
			url TEXT NOT NULL,
			secret TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			headers JSONB NOT NULL DEFAULT '{}',
			retry_policy JSONB NOT NULL DEFAULT '{"max_attempts":4,"backoff_seconds":[10,30,90]}',
			is_active BOOLEAN NOT NULL DEFAULT true,
			filter_expression TEXT DEFAULT '',
			circuit_breaker_threshold INTEGER DEFAULT 5,
			circuit_status TEXT DEFAULT 'closed',
			circuit_opened_at TIMESTAMPTZ,
			consecutive_failures INTEGER DEFAULT 0,
			ordered BOOLEAN NOT NULL DEFAULT false,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW());
		CREATE TABLE webhook_deliveries (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			subscription_id UUID NOT NULL REFERENCES webhook_subscriptions(id) ON DELETE CASCADE,
			event_api_id UUID NOT NULL,
			kafka_partition INTEGER NOT NULL,
			kafka_offset BIGINT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			attempts INTEGER NOT NULL DEFAULT 0,
			last_status_code INTEGER,
			last_error TEXT,
			next_retry_at TIMESTAMPTZ,
			completed_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			seq BIGSERIAL,
			payload BYTEA,
			ordering_key BYTEA,
			holds_lane BOOLEAN NOT NULL DEFAULT false,
			reason TEXT);
		CREATE UNIQUE INDEX idx_webhook_deliveries_holder
			ON webhook_deliveries (subscription_id, sha256(coalesce(ordering_key, ''::bytea)))
			WHERE holds_lane`); err != nil {
		t.Fatal(err)
	}
	return db
}

func newSub(t *testing.T, db *pgxpool.Pool, ordered bool) (sub, api uuid.UUID) {
	t.Helper()
	api = uuid.New()
	if err := db.QueryRow(context.Background(), `INSERT INTO webhook_subscriptions (event_api_id, url, ordered)
		VALUES ($1, 'http://hook', $2) RETURNING id`, api, ordered).Scan(&sub); err != nil {
		t.Fatal(err)
	}
	return sub, api
}

// key is a message key; keys are bytes, not text.
func key(s string) []byte { return []byte(s) }

func enqueue(t *testing.T, r *WebhookRepository, sub, api uuid.UUID, offset int64, k []byte) {
	t.Helper()
	if err := r.Enqueue(context.Background(), []NewDelivery{{
		SubscriptionID: sub, EventApiID: api, Offset: offset, OrderingKey: k,
		Payload: []byte(fmt.Sprintf(`{"offset":%d}`, offset)),
	}}); err != nil {
		t.Fatal(err)
	}
}

// claimed are the payloads ClaimDue returns, sorted.
func claimed(t *testing.T, r *WebhookRepository, lease time.Duration) ([]string, []OutboxDelivery) {
	t.Helper()
	ds, err := r.ClaimDue(context.Background(), 100, lease)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range ds {
		out = append(out, string(d.Payload))
	}
	sort.Strings(out)
	return out, ds
}

func TestOutboxClaimsDueDeliveriesOnce(t *testing.T) {
	db := outboxDB(t)
	r := NewWebhookRepository(db, zap.NewNop())
	sub, api := newSub(t, db, false)
	enqueue(t, r, sub, api, 1, key("a"))
	enqueue(t, r, sub, api, 2, key("a"))

	got, _ := claimed(t, r, 300*time.Millisecond)
	if fmt.Sprint(got) != `[{"offset":1} {"offset":2}]` {
		t.Fatalf("claimed %v", got)
	}
	if got, _ := claimed(t, r, time.Minute); len(got) != 0 {
		t.Fatalf("claimed again within the lease: %v", got)
	}
	// A sender that died: after the lease, the deliveries are due again.
	time.Sleep(400 * time.Millisecond)
	if got, _ := claimed(t, r, time.Minute); len(got) != 2 {
		t.Fatalf("after the lease: %v", got)
	}
}

func TestOutboxConcurrentClaimsNeverShareADelivery(t *testing.T) {
	db := outboxDB(t)
	r := NewWebhookRepository(db, zap.NewNop())
	sub, api := newSub(t, db, false)
	for i := int64(0); i < 50; i++ {
		enqueue(t, r, sub, api, i, nil)
	}
	var (
		mu   sync.Mutex
		seen = map[uuid.UUID]int{}
		wg   sync.WaitGroup
	)
	for w := 0; w < 5; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				ds, err := r.ClaimDue(context.Background(), 3, time.Minute)
				if err != nil {
					t.Error(err)
					return
				}
				if len(ds) == 0 {
					return
				}
				mu.Lock()
				for _, d := range ds {
					seen[d.ID]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(seen) != 50 {
		t.Fatalf("claimed %d of 50", len(seen))
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("%s claimed %d times", id, n)
		}
	}
}

// An ordered subscription gets one delivery at a time per key, and per
// subscription for messages without a key, in the order enqueued; a
// delivery waiting for its retry holds its lane.
func TestOutboxKeepsOrderPerKey(t *testing.T) {
	db := outboxDB(t)
	r := NewWebhookRepository(db, zap.NewNop())
	ctx := context.Background()
	sub, api := newSub(t, db, true)
	enqueue(t, r, sub, api, 1, key("a"))
	enqueue(t, r, sub, api, 2, key("a"))
	enqueue(t, r, sub, api, 3, key("b"))
	enqueue(t, r, sub, api, 4, nil)
	enqueue(t, r, sub, api, 5, nil)

	got, ds := claimed(t, r, time.Minute)
	if fmt.Sprint(got) != `[{"offset":1} {"offset":3} {"offset":4}]` {
		t.Fatalf("claimed %v, want the head of each lane", got)
	}
	for _, d := range ds {
		switch string(d.Payload) {
		case `{"offset":1}`:
			if err := r.MarkRetry(ctx, d, 500, "HTTP 500", time.Now().Add(-time.Second)); err != nil {
				t.Fatal(err)
			}
		default:
			if err := r.MarkDelivered(ctx, d, 200); err != nil {
				t.Fatal(err)
			}
		}
	}
	got, ds = claimed(t, r, time.Minute)
	if fmt.Sprint(got) != `[{"offset":1} {"offset":5}]` {
		t.Fatalf("claimed %v: a retry must hold its lane", got)
	}
	for _, d := range ds {
		if err := r.MarkDelivered(ctx, d, 200); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := claimed(t, r, time.Minute); fmt.Sprint(got) != `[{"offset":2}]` {
		t.Fatalf("claimed %v", got)
	}
}

func TestOutboxRetryWaitsForItsTime(t *testing.T) {
	db := outboxDB(t)
	r := NewWebhookRepository(db, zap.NewNop())
	ctx := context.Background()
	sub, api := newSub(t, db, false)
	enqueue(t, r, sub, api, 1, nil)
	_, ds := claimed(t, r, time.Minute)
	if err := r.MarkRetry(ctx, ds[0], 503, "HTTP 503", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, _ := claimed(t, r, time.Minute); len(got) != 0 {
		t.Fatalf("a retry due in an hour was claimed: %v", got)
	}
	var attempts int
	var status string
	if err := db.QueryRow(ctx, `SELECT attempts, status FROM webhook_deliveries WHERE id = $1`, ds[0].ID).Scan(&attempts, &status); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || status != "pending" {
		t.Fatalf("attempts %d, status %s", attempts, status)
	}
}

func TestOutboxFinalStates(t *testing.T) {
	db := outboxDB(t)
	r := NewWebhookRepository(db, zap.NewNop())
	ctx := context.Background()
	sub, api := newSub(t, db, false)
	for i := int64(1); i <= 3; i++ {
		enqueue(t, r, sub, api, i, nil)
	}
	_, ds := claimed(t, r, time.Minute)
	sort.Slice(ds, func(i, j int) bool { return string(ds[i].Payload) < string(ds[j].Payload) })
	if err := r.MarkDelivered(ctx, ds[0], 204); err != nil {
		t.Fatal(err)
	}
	if err := r.MarkFailed(ctx, ds[1], 500, "HTTP 500"); err != nil {
		t.Fatal(err)
	}
	if err := r.MarkSkipped(ctx, ds[2], "circuit_open"); err != nil {
		t.Fatal(err)
	}
	type row struct {
		status   string
		attempts int
		payload  bool
		reason   *string
		done     bool
	}
	circuitOpen := "circuit_open"
	for i, want := range []row{
		{"success", 1, false, nil, true},
		{"failed", 1, true, nil, true},
		{"skipped", 0, true, &circuitOpen, true},
	} {
		var got row
		var payload []byte
		var completed *time.Time
		if err := db.QueryRow(ctx, `SELECT status, attempts, payload, reason, completed_at FROM webhook_deliveries WHERE id = $1`,
			ds[i].ID).Scan(&got.status, &got.attempts, &payload, &got.reason, &completed); err != nil {
			t.Fatal(err)
		}
		got.payload, got.done = payload != nil, completed != nil
		if got.status != want.status || got.attempts != want.attempts || got.payload != want.payload ||
			got.done != want.done || fmt.Sprint(deref(got.reason)) != fmt.Sprint(deref(want.reason)) {
			t.Errorf("delivery %d: %+v, want %+v", i, got, want)
		}
	}
	if got, _ := claimed(t, r, time.Minute); len(got) != 0 {
		t.Fatalf("final deliveries claimed: %v", got)
	}
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// The circuit opens at the threshold of final failures; one probe at a
// time passes once the cooldown is over; a success closes it.
func TestCircuitBreaker(t *testing.T) {
	db := outboxDB(t)
	r := NewWebhookRepository(db, zap.NewNop())
	ctx := context.Background()
	sub, _ := newSub(t, db, false)
	if _, err := db.Exec(ctx, `UPDATE webhook_subscriptions SET circuit_breaker_threshold = 2 WHERE id = $1`, sub); err != nil {
		t.Fatal(err)
	}
	status := func() string {
		var s string
		if err := db.QueryRow(ctx, `SELECT circuit_status FROM webhook_subscriptions WHERE id = $1`, sub).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if err := r.RecordFailure(ctx, sub); err != nil || status() != "closed" {
		t.Fatalf("one failure: %v, %s", err, status())
	}
	if err := r.RecordFailure(ctx, sub); err != nil || status() != "open" {
		t.Fatalf("threshold: %v, %s", err, status())
	}
	if ok, err := r.TryProbe(ctx, sub, time.Hour); err != nil || ok {
		t.Fatalf("probe during the cooldown: %v, %v", ok, err)
	}
	// The cooldown is over.
	if _, err := db.Exec(ctx, `UPDATE webhook_subscriptions SET circuit_opened_at = now() - interval '2 hours' WHERE id = $1`, sub); err != nil {
		t.Fatal(err)
	}
	var wins int
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := r.TryProbe(ctx, sub, time.Hour)
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 || status() != "half-open" {
		t.Fatalf("%d probes, status %s", wins, status())
	}
	// A probe that never reported is replaced after a cooldown.
	if ok, _ := r.TryProbe(ctx, sub, time.Hour); ok {
		t.Fatal("a second probe during the probe's cooldown")
	}
	if _, err := db.Exec(ctx, `UPDATE webhook_subscriptions SET circuit_opened_at = now() - interval '2 hours' WHERE id = $1`, sub); err != nil {
		t.Fatal(err)
	}
	if ok, _ := r.TryProbe(ctx, sub, time.Hour); !ok {
		t.Fatal("a stale half-open circuit was not probed again")
	}
	if err := r.RecordFailure(ctx, sub); err != nil || status() != "open" {
		t.Fatalf("failed probe: %v, %s", err, status())
	}
	if ok, _ := r.TryProbe(ctx, sub, time.Hour); ok {
		t.Fatal("a failed probe must restart the cooldown")
	}
	if err := r.RecordSuccess(ctx, sub); err != nil || status() != "closed" {
		t.Fatalf("success: %v, %s", err, status())
	}
}

func TestPurgeCompletedKeepsRecentAndPending(t *testing.T) {
	db := outboxDB(t)
	r := NewWebhookRepository(db, zap.NewNop())
	ctx := context.Background()
	sub, api := newSub(t, db, false)
	for i := int64(1); i <= 4; i++ {
		enqueue(t, r, sub, api, i, nil)
	}
	if _, err := db.Exec(ctx, `UPDATE webhook_deliveries SET status = 'success', completed_at = now() - interval '10 days' WHERE kafka_offset IN (1, 2)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE webhook_deliveries SET status = 'failed', completed_at = now() - interval '1 day' WHERE kafka_offset = 3`); err != nil {
		t.Fatal(err)
	}
	n, err := r.PurgeCompleted(ctx, time.Now().Add(-7*24*time.Hour), 1)
	if err != nil || n != 1 {
		t.Fatalf("first batch: %d, %v", n, err)
	}
	n, err = r.PurgeCompleted(ctx, time.Now().Add(-7*24*time.Hour), 100)
	if err != nil || n != 1 {
		t.Fatalf("second batch: %d, %v", n, err)
	}
	var left []int64
	rows, err := db.Query(ctx, `SELECT kafka_offset FROM webhook_deliveries ORDER BY kafka_offset`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var o int64
		_ = rows.Scan(&o)
		left = append(left, o)
	}
	if fmt.Sprint(left) != "[3 4]" {
		t.Fatalf("left %v, want the recent failure and the pending delivery", left)
	}
}

// The sender reads a subscription's ordering and policy; a deleted one is
// pgx.ErrNoRows.
func TestGetSubscriptionReadsTheDeliverySettings(t *testing.T) {
	db := outboxDB(t)
	r := NewWebhookRepository(db, zap.NewNop())
	sub, _ := newSub(t, db, true)
	got, err := r.GetSubscriptionByID(context.Background(), sub)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Ordered || got.RetryPolicy.MaxAttempts != 4 || len(got.RetryPolicy.BackoffSeconds) != 3 {
		t.Fatalf("subscription %+v", got)
	}
	if _, err := r.GetSubscriptionByID(context.Background(), uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("unknown subscription: %v", err)
	}
}
