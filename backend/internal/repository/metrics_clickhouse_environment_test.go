// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/model"
)

// clickHouseDB opens a fresh database on TEST_CLICKHOUSE_ADDR (user and
// password test), dropped at the end.
func clickHouseDB(t *testing.T) ClickHouseConn {
	t.Helper()
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set")
	}
	ctx := context.Background()
	admin, err := NewClickHouseConn(addr, "default", "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	name := "t_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = admin.Exec(context.Background(), "DROP DATABASE "+name)
		_ = admin.Close()
	})
	conn, err := NewClickHouseConn(addr, name, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// A ClickHouse store made before metrics had an environment gains one,
// and keeps the rows of two environments with the same route apart. (The
// rollups are not exercised: on ClickHouse 24 they fail on their ts alias,
// before and after this change.)
func TestClickHouseMetricsKeepEnvironmentsApart(t *testing.T) {
	conn := clickHouseDB(t)
	ctx := context.Background()
	// the tables as an earlier release made them
	for _, ddl := range clickhouseDDL {
		if !strings.Contains(ddl, "TABLE IF NOT EXISTS metrics_") {
			continue
		}
		old := strings.ReplaceAll(ddl, ",\n\t\tenvironment_id    UUID", "")
		old = strings.ReplaceAll(old, "ORDER BY (ts, route_id, consumer_name, environment_id)", "ORDER BY (ts, route_id, consumer_name)")
		if old == ddl {
			t.Fatalf("could not make the earlier schema of %.40s", ddl)
		}
		if err := conn.Exec(ctx, old); err != nil {
			t.Fatal(err)
		}
	}
	ts := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Minute)
	if err := conn.Exec(ctx, `INSERT INTO metrics_1m (ts, route_id, consumer_name, requests_total) VALUES (?, '42', '', 1)`, ts); err != nil {
		t.Fatal(err)
	}
	for range 2 { // and again: nothing left to add
		if err := EnsureClickHouseSchema(ctx, conn); err != nil {
			t.Fatal(err)
		}
	}
	repo := NewClickHouseMetricsRepository(conn)
	prod, stage := uuid.New(), uuid.New()
	row := func(env uuid.UUID, n int) model.MetricsRow {
		return model.MetricsRow{Ts: ts, EnvironmentID: env, RouteID: "42", RequestsTotal: n, Status2xx: n, LatencyCount: n}
	}
	if err := repo.BatchUpsertMinute(ctx, []model.MetricsRow{row(prod, 7), row(stage, 3)}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"metrics_1m"} {
		if err := conn.Exec(ctx, "OPTIMIZE TABLE "+table+" FINAL"); err != nil {
			t.Fatal(err)
		}
		var rows uint64
		if err := conn.QueryRow(ctx, "SELECT count() FROM "+table).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 3 {
			t.Errorf("%s: %d rows after merging, want one per environment (3)", table, rows)
		}
	}
	// through the filter the queries use (Summary and TopRoutes scan
	// sums into int64, which the driver refuses on ClickHouse 24)
	from, to := ts.Add(-time.Minute), ts.Add(time.Minute)
	for _, c := range []struct {
		envs []uuid.UUID
		want uint64
	}{
		{[]uuid.UUID{prod}, 7},
		{[]uuid.UUID{stage}, 3},
		{[]uuid.UUID{prod, uuid.Nil}, 8},
		{nil, 11},
	} {
		table, where, args := chResolveFilter(MetricsFilter{Environments: c.envs, From: from, To: to})
		var total uint64
		if err := conn.QueryRow(ctx, "SELECT sum(requests_total) FROM "+table+" WHERE "+where, args...).Scan(&total); err != nil {
			t.Fatal(err)
		}
		if total != c.want {
			t.Errorf("requests of %v: %d, want %d", c.envs, total, c.want)
		}
	}
}
