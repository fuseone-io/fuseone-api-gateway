// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"testing"

	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/migrations"
)

const planBindingMigration = "000072_plan_binding_guard"

// 000072 only adds the guard of route bindings: it goes back and comes
// again, and without it a binding is an ordinary field.
func TestPlanBindingGuardGoesBackAndComesAgain(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	env := testdb.Env(t, pool, "prd")
	if _, err := pool.Exec(ctx, `INSERT INTO gateway_config_revisions (environment_id) VALUES ($1) ON CONFLICT DO NOTHING`, env); err != nil {
		t.Fatal(err)
	}
	bound := `{"id":"r","uri":"/x","plan_binding":{"api_id":"00000000-0000-4000-8000-0000000000a1"}}`
	insert := func() error {
		_, err := pool.Exec(ctx, `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
			VALUES ($1, 'routes', 'r', $2, 1) ON CONFLICT (environment_id, kind, resource_id) DO UPDATE SET value = EXCLUDED.value`, env, bound)
		return err
	}
	if err := insert(); err == nil {
		t.Fatal("a binding written outside a publication")
	}
	down, err := migrations.FS.ReadFile(planBindingMigration + ".down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(down)); err != nil {
		t.Fatalf("down: %v", err)
	}
	if err := insert(); err != nil {
		t.Fatalf("after the down migration: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM gateway_resources WHERE environment_id = $1`, env); err != nil {
		t.Fatal(err)
	}
	up, err := migrations.FS.ReadFile(planBindingMigration + ".up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(up)); err != nil {
		t.Fatalf("up after down: %v", err)
	}
	if err := insert(); err == nil {
		t.Fatal("a binding written outside a publication after migrating again")
	}
}
