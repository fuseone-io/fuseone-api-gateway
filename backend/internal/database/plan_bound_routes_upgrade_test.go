// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/migrations"
)

const (
	planBoundRoutesMigration = "000073_plan_bound_routes"
	snapshotBudgetMigration  = "000077_plan_snapshot_budget"
)

func runMigration(t *testing.T, pool *pgxpool.Pool, name string) error {
	t.Helper()
	sql, err := migrations.FS.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(context.Background(), string(sql))
	return err
}

// 000073 goes back and comes again. Coming, it gives every materialized
// access generation a new one, so projections stored by an earlier control
// plane are made again; it refuses a route bound in its earlier form.
func TestPlanBoundRoutesGoBackAndComeAgain(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	env := testdb.Env(t, pool, "prd")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	scalar := func(q string, args ...any) int64 {
		t.Helper()
		var n int64
		if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	// The budget of 000077 measures plan_bound_routes: it goes first, and
	// comes back last.
	if err := runMigration(t, pool, snapshotBudgetMigration+".down.sql"); err != nil {
		t.Fatalf("down of %s: %v", snapshotBudgetMigration, err)
	}
	if err := runMigration(t, pool, planBoundRoutesMigration+".down.sql"); err != nil {
		t.Fatalf("down: %v", err)
	}
	if scalar(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'plan_bound_routes'`) != 0 ||
		scalar(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'data_plane_streams' AND column_name = 'confirmed_lease_revision'`) != 0 {
		t.Fatal("down left the table or the column")
	}
	exec(`INSERT INTO gateway_config_revisions (environment_id) VALUES ($1) ON CONFLICT DO NOTHING`, env)
	exec(`INSERT INTO plan_access_generations (environment_id, desired, materialized) VALUES ($1, 3, 3)
		ON CONFLICT (environment_id) DO UPDATE SET desired = 3, materialized = 3`, env)

	// A route bound as 000072 left it, served open to an earlier gateway.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('fuseone.plan_binding_writer', 'publication', true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
		VALUES ($1, 'routes', 'r', '{"id":"r","uri":"/x","plan_binding":{"api_id":"a"}}', 1)`, env); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := runMigration(t, pool, planBoundRoutesMigration+".up.sql"); err == nil || !strings.Contains(err.Error(), "bound") {
		t.Fatalf("up with a bound route: %v", err)
	}
	exec(`ALTER TABLE gateway_resources DISABLE TRIGGER plan_binding_guard`)
	exec(`DELETE FROM gateway_resources WHERE environment_id = $1`, env)
	exec(`ALTER TABLE gateway_resources ENABLE TRIGGER plan_binding_guard`)

	if err := runMigration(t, pool, planBoundRoutesMigration+".up.sql"); err != nil {
		t.Fatalf("up after down: %v", err)
	}
	if err := runMigration(t, pool, snapshotBudgetMigration+".up.sql"); err != nil {
		t.Fatalf("up of %s: %v", snapshotBudgetMigration, err)
	}
	if d, m := scalar(`SELECT desired FROM plan_access_generations WHERE environment_id = $1`, env),
		scalar(`SELECT materialized FROM plan_access_generations WHERE environment_id = $1`, env); d != 4 || m != 3 {
		t.Fatalf("generations %d/%d", d, m)
	}
	if scalar(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'data_plane_streams' AND column_name = 'confirmed_lease_revision'`) != 1 {
		t.Fatal("no confirmed_lease_revision")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO plan_bound_routes (environment_id, resource_id, value, revision) VALUES ($1, 'r', '{}', 1)`, env); err == nil {
		t.Fatal("a bound route written outside a publication")
	}
}
