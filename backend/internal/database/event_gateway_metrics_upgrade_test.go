// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"testing"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/database"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// the migration that gives each Event Gateway replica its own metrics rows
const eventGatewayMetricsInstances = "000062"

// The samples written before the upgrade (one row per minute for every
// replica) keep their totals: the average latency becomes the total it
// came from. Then each replica writes its own row for the same minute.
func TestEventGatewayMetricsUpgrade(t *testing.T) {
	pool, _ := testdb.Empty(t)
	ctx := context.Background()
	if err := database.MigrateBefore(ctx, pool, eventGatewayMetricsInstances); err != nil {
		t.Fatal(err)
	}
	var conn, api string
	if err := pool.QueryRow(ctx, `INSERT INTO kafka_connections (name, brokers) VALUES ('k', '{k:9092}') RETURNING id`).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO event_apis (name, slug, kafka_connection_id, topic_name)
		VALUES ('orders', 'orders', $1, 'orders') RETURNING id`, conn).Scan(&api); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO event_gateway_metrics (ts, event_api_id, produce_total, produce_latency_avg, sse_connections)
		VALUES ('2026-12-28T10:00:00Z', $1, 4, 2.5, 3), ('2026-12-28T10:01:00Z', $1, 0, 0, 1)`, api); err != nil {
		t.Fatal(err)
	}

	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}

	var latencyUs, produce int64
	var instance string
	if err := pool.QueryRow(ctx, `SELECT instance, produce_total, produce_latency_us FROM event_gateway_metrics
		WHERE ts = '2026-12-28T10:00:00Z'`).Scan(&instance, &produce, &latencyUs); err != nil {
		t.Fatal(err)
	}
	if instance != "" || produce != 4 || latencyUs != 10000 {
		t.Fatalf("upgraded row: instance %q, produce %d, latency %dus; want \"\", 4, 10000", instance, produce, latencyUs)
	}
	// A replica's row for a minute already there is a row of its own.
	if _, err := pool.Exec(ctx, `INSERT INTO event_gateway_metrics (ts, event_api_id, instance, produce_total)
		VALUES ('2026-12-28T10:00:00Z', $1, 'eg-0', 1), ('2026-12-28T10:00:00Z', $1, 'eg-1', 1)`, api); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO event_gateway_metrics (ts, event_api_id, instance, produce_total)
		VALUES ('2026-12-28T10:00:00Z', $1, 'eg-0', 1)`, api); err == nil {
		t.Fatal("a second row for the same minute, Event API and replica was accepted")
	}
	var column bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_name = 'event_gateway_metrics' AND column_name = 'produce_latency_avg')`).Scan(&column); err != nil {
		t.Fatal(err)
	}
	if column {
		t.Fatal("produce_latency_avg is still there")
	}
}
