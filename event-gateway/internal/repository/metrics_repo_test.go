// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/event-gateway/internal/metrics"
)

// metricsDB is a pool on a schema of its own with event_gateway_metrics as
// the backend's migrations leave it (000030, 000062).
func metricsDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	name := fmt.Sprintf("egmetrics_%d", rand.Int64())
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
		CREATE TABLE event_apis (id UUID PRIMARY KEY);
		CREATE TABLE event_gateway_metrics (
			ts                  TIMESTAMPTZ NOT NULL,
			event_api_id        UUID NOT NULL REFERENCES event_apis(id) ON DELETE CASCADE,
			produce_total       BIGINT NOT NULL DEFAULT 0,
			produce_errors      BIGINT NOT NULL DEFAULT 0,
			consume_total       BIGINT NOT NULL DEFAULT 0,
			consume_messages    BIGINT NOT NULL DEFAULT 0,
			sse_connections     INTEGER NOT NULL DEFAULT 0,
			sse_messages        BIGINT NOT NULL DEFAULT 0,
			ws_connections      INTEGER NOT NULL DEFAULT 0,
			ws_messages_in      BIGINT NOT NULL DEFAULT 0,
			ws_messages_out     BIGINT NOT NULL DEFAULT 0,
			webhook_total       BIGINT NOT NULL DEFAULT 0,
			webhook_success     BIGINT NOT NULL DEFAULT 0,
			webhook_failed      BIGINT NOT NULL DEFAULT 0,
			instance            TEXT NOT NULL DEFAULT '',
			produce_latency_us  BIGINT NOT NULL DEFAULT 0,
			UNIQUE (ts, event_api_id, instance))`); err != nil {
		t.Fatal(err)
	}
	return db
}

func newAPI(t *testing.T, db *pgxpool.Pool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := db.Exec(context.Background(), `INSERT INTO event_apis (id) VALUES ($1)`, id); err != nil {
		t.Fatal(err)
	}
	return id
}

type row struct {
	instance                               string
	produce, latencyUs, sse, ws, delivered int64
}

func rowsAt(t *testing.T, db *pgxpool.Pool, ts time.Time, api uuid.UUID) map[string]row {
	t.Helper()
	rows, err := db.Query(context.Background(), `
		SELECT instance, produce_total, produce_latency_us, sse_connections, ws_connections, webhook_success
		FROM event_gateway_metrics WHERE ts = $1 AND event_api_id = $2`, ts, api)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]row{}
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.instance, &r.produce, &r.latencyUs, &r.sse, &r.ws, &r.delivered); err != nil {
			t.Fatal(err)
		}
		out[r.instance] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// Each replica writes its own row; a second write of the same minute (a
// restart under the same name) adds its counters and replaces its gauges.
func TestWriteSamples(t *testing.T) {
	db := metricsDB(t)
	r := NewMetricsRepository(db)
	ctx := context.Background()
	api := newAPI(t, db)
	ts := time.Date(2026, 12, 28, 10, 15, 0, 0, time.UTC)

	if err := r.WriteSamples(ctx, ts, "eg-0", []metrics.Sample{{EventApiID: api, ProduceTotal: 3, ProduceLatencyUs: 900, SSEConnections: 2}}); err != nil {
		t.Fatal(err)
	}
	if err := r.WriteSamples(ctx, ts, "eg-1", []metrics.Sample{{EventApiID: api, ProduceTotal: 4, WSConnections: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := r.WriteSamples(ctx, ts, "eg-0", []metrics.Sample{{EventApiID: api, ProduceTotal: 1, ProduceLatencyUs: 100, SSEConnections: 1, WebhookSuccess: 5}}); err != nil {
		t.Fatal(err)
	}
	got := rowsAt(t, db, ts, api)
	want := map[string]row{
		"eg-0": {instance: "eg-0", produce: 4, latencyUs: 1000, sse: 1, delivered: 5},
		"eg-1": {instance: "eg-1", produce: 4, ws: 1},
	}
	if len(got) != len(want) || got["eg-0"] != want["eg-0"] || got["eg-1"] != want["eg-1"] {
		t.Fatalf("rows\n got %+v\nwant %+v", got, want)
	}
}

// The counters of an Event API deleted meanwhile are dropped: they do not
// fail the other rows, nor every later minute.
func TestWriteSamplesSkipsDeletedAPIs(t *testing.T) {
	db := metricsDB(t)
	r := NewMetricsRepository(db)
	ctx := context.Background()
	api := newAPI(t, db)
	ts := time.Date(2026, 12, 28, 10, 16, 0, 0, time.UTC)
	if err := r.WriteSamples(ctx, ts, "eg-0", []metrics.Sample{
		{EventApiID: uuid.New(), ProduceTotal: 9},
		{EventApiID: api, ProduceTotal: 2},
	}); err != nil {
		t.Fatal(err)
	}
	if got := rowsAt(t, db, ts, api)["eg-0"].produce; got != 2 {
		t.Fatalf("produce_total %d, want 2", got)
	}
	var n int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM event_gateway_metrics`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("%d rows, want 1", n)
	}
}

func TestPurgeSamples(t *testing.T) {
	db := metricsDB(t)
	r := NewMetricsRepository(db)
	ctx := context.Background()
	api := newAPI(t, db)
	now := time.Now().UTC().Truncate(time.Minute)
	for i := range 5 {
		ts := now.Add(-time.Duration(i) * 24 * time.Hour)
		if err := r.WriteSamples(ctx, ts, "eg-0", []metrics.Sample{{EventApiID: api, ProduceTotal: 1}}); err != nil {
			t.Fatal(err)
		}
	}
	// Days 3 and 4 are older than 2.5 days; one batch of 1 leaves one.
	before := now.Add(-60 * time.Hour)
	if n, err := r.PurgeSamples(ctx, before, 1); err != nil || n != 1 {
		t.Fatalf("first batch: %d, %v; want 1", n, err)
	}
	if n, err := r.PurgeSamples(ctx, before, 10); err != nil || n != 1 {
		t.Fatalf("second batch: %d, %v; want 1", n, err)
	}
	var left int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM event_gateway_metrics WHERE ts < $1`, before).Scan(&left); err != nil {
		t.Fatal(err)
	}
	var kept int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM event_gateway_metrics`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if left != 0 || kept != 3 {
		t.Fatalf("left %d old rows and %d in all; want 0 and 3", left, kept)
	}
}
