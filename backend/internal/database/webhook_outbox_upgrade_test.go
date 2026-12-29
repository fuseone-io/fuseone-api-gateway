// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"math/rand/v2"
	"testing"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/database"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// the migration that turns the webhook delivery log into an outbox
const webhookOutbox = "000059"

// Deliveries the older Event Gateway left pending were retried in its
// memory, without their body: the upgrade ends them as failed, with the
// reason, which the ones that failed get too. Subscriptions keep their retry policy and are not ordered;
// new ones get four attempts by default.
func TestWebhookOutboxUpgrade(t *testing.T) {
	pool, _ := testdb.Empty(t)
	ctx := context.Background()
	if err := database.MigrateBefore(ctx, pool, webhookOutbox); err != nil {
		t.Fatal(err)
	}
	var sub, api string
	if err := pool.QueryRow(ctx, `WITH c AS (INSERT INTO kafka_connections (name, brokers) VALUES ('k', '{k:9092}') RETURNING id)
		INSERT INTO event_apis (name, slug, kafka_connection_id, topic_name) SELECT 'Orders', 'orders', id, 'orders' FROM c
		RETURNING id`).Scan(&api); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO webhook_subscriptions (event_api_id, url) VALUES ($1, 'https://example.test/hook')
		RETURNING id`, api).Scan(&sub); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO webhook_deliveries (subscription_id, event_api_id, kafka_partition, kafka_offset, status, attempts, last_error, next_retry_at)
		VALUES ($1, $2, 0, 1, 'pending', 1, 'HTTP 503', now()), ($1, $2, 0, 2, 'success', 1, NULL, NULL),
		       ($1, $2, 0, 5, 'failed', 3, 'HTTP 500', NULL)`, sub, api); err != nil {
		t.Fatal(err)
	}

	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}

	var status, reason, lastError string
	var done bool
	if err := pool.QueryRow(ctx, `SELECT status, reason, last_error, completed_at IS NOT NULL AND next_retry_at IS NULL
		FROM webhook_deliveries WHERE kafka_offset = 1`).Scan(&status, &reason, &lastError, &done); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || reason != "no_payload" || lastError != "HTTP 503" || !done {
		t.Fatalf("pending delivery after the upgrade: %s %s %q done=%v", status, reason, lastError, done)
	}
	var noReason bool
	if err := pool.QueryRow(ctx, `SELECT status, reason IS NULL FROM webhook_deliveries WHERE kafka_offset = 2`).Scan(&status, &noReason); err != nil || status != "success" || !noReason {
		t.Fatalf("delivered: %s, no reason %v (%v)", status, noReason, err)
	}
	if err := pool.QueryRow(ctx, `SELECT reason FROM webhook_deliveries WHERE kafka_offset = 5`).Scan(&reason); err != nil || reason != "no_payload" {
		t.Fatalf("failed: reason %s (%v)", reason, err)
	}

	var ordered bool
	var policy string
	if err := pool.QueryRow(ctx, `SELECT ordered, retry_policy::text FROM webhook_subscriptions WHERE id = $1`, sub).Scan(&ordered, &policy); err != nil {
		t.Fatal(err)
	}
	if ordered || policy != `{"max_attempts": 3, "backoff_seconds": [10, 30, 90]}` {
		t.Fatalf("existing subscription: ordered=%v policy %s", ordered, policy)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO webhook_subscriptions (event_api_id, url) VALUES ($1, 'https://example.test/b')
		RETURNING retry_policy::text`, api).Scan(&policy); err != nil {
		t.Fatal(err)
	}
	if policy != `{"max_attempts": 4, "backoff_seconds": [10, 30, 90]}` {
		t.Fatalf("new subscription: policy %s", policy)
	}

	// New deliveries are numbered in the order they are written.
	var first, second int64
	if err := pool.QueryRow(ctx, `INSERT INTO webhook_deliveries (subscription_id, event_api_id, kafka_partition, kafka_offset, payload, ordering_key)
		VALUES ($1, $2, 0, 3, '{}', 'k') RETURNING seq`, sub, api).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO webhook_deliveries (subscription_id, event_api_id, kafka_partition, kafka_offset, payload)
		VALUES ($1, $2, 0, 4, '{}') RETURNING seq`, sub, api).Scan(&second); err != nil {
		t.Fatal(err)
	}
	if second <= first {
		t.Fatalf("seq %d then %d", first, second)
	}

	// A binary Kafka key can exceed the size of a PostgreSQL index entry.
	key := make([]byte, 4096)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range key {
		key[i] = byte(rng.Uint32())
	}
	if _, err := pool.Exec(ctx, `INSERT INTO webhook_deliveries
        (subscription_id, event_api_id, kafka_partition, kafka_offset, payload, ordering_key, status)
        VALUES ($1, $2, 0, 6, '{}', $3, 'pending')`, sub, api, key); err != nil {
		t.Fatalf("enqueue with a 4 KiB key: %v", err)
	}
}
