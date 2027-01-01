// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"testing"

	"github.com/fuseone/api-gateway/internal/testdb"
)

const planWriterFenceMigration = "000074_plan_writer_fence"

// 000074 fences the gateway configuration of environments with an adhered
// API from unchecked writers; it goes back and comes again.
func TestPlanWriterFenceGoesBackAndComesAgain(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	env := testdb.Env(t, pool, "prd")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO gateway_config_revisions (environment_id) VALUES ($1) ON CONFLICT DO NOTHING`, env)
	exec(`ALTER TABLE api_plan_adhesions DISABLE TRIGGER USER`)
	exec(`INSERT INTO api_definitions (id, name, definition) VALUES ('00000000-0000-4000-8000-0000000000a1', 'a', '{}')`)
	exec(`INSERT INTO api_plan_adhesions (api_definition_id, environment_id) VALUES ('00000000-0000-4000-8000-0000000000a1', $1)`, env)
	exec(`ALTER TABLE api_plan_adhesions ENABLE TRIGGER USER`)
	write := func() error {
		_, err := pool.Exec(ctx, `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
			VALUES ($1, 'global_rules', 'g', '{"id":"g"}', 1) ON CONFLICT (environment_id, kind, resource_id) DO UPDATE SET revision = 2`, env)
		return err
	}
	if err := write(); err == nil {
		t.Fatal("an unchecked write where an API adhered")
	}
	if err := runMigration(t, pool, planWriterFenceMigration+".down.sql"); err != nil {
		t.Fatalf("down: %v", err)
	}
	if err := write(); err != nil {
		t.Fatalf("after the down migration: %v", err)
	}
	if err := runMigration(t, pool, planWriterFenceMigration+".up.sql"); err != nil {
		t.Fatalf("up after down: %v", err)
	}
	if err := write(); err == nil {
		t.Fatal("an unchecked write after migrating again")
	}
	// A checked writer's transaction.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT set_config('fuseone.gateway_writer', 'checked', true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE gateway_resources SET revision = 3 WHERE environment_id = $1`, env); err != nil {
		t.Fatalf("a checked writer: %v", err)
	}
}
