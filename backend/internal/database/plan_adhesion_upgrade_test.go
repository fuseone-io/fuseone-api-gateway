// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"testing"

	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/migrations"
)

const planAdhesionMigration = "000071_plan_adhesion_guards"

// 000071 only adds the guards that keep legacy dependencies out of an
// adhered API: it goes back and comes again with no data of its own.
func TestPlanAdhesionGuardsGoBackAndComeAgain(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	guards := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM pg_trigger WHERE NOT tgisinternal
			AND tgname LIKE 'plan_adhesion_keeps_%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := guards(); n != 3 {
		t.Fatalf("%d guards after migrating", n)
	}
	down, err := migrations.FS.ReadFile(planAdhesionMigration + ".down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(down)); err != nil {
		t.Fatalf("down: %v", err)
	}
	if n := guards(); n != 0 {
		t.Fatalf("%d guards after the down migration", n)
	}
	var fn int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM pg_proc WHERE proname = 'plan_adhesion_dependencies'`).Scan(&fn); err != nil || fn != 0 {
		t.Fatalf("function left after the down migration (%d, %v)", fn, err)
	}
	up, err := migrations.FS.ReadFile(planAdhesionMigration + ".up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(up)); err != nil {
		t.Fatalf("up after down: %v", err)
	}
	if n := guards(); n != 3 {
		t.Fatalf("%d guards after migrating again", n)
	}
}
