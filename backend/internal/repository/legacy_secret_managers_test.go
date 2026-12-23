// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/migrations"
)

// Migration 40 removes the console's old secret manager list, but only when
// nothing is in it: a list someone filled stays, with a warning, until its
// managers are moved to the gateway.
func TestLegacySecretManagersGoOnlyWhenEmpty(t *testing.T) {
	ctx := context.Background()
	read := func(t *testing.T, name string) string {
		t.Helper()
		sql, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(sql)
	}
	up := read(t, "000040_drop_console_secret_managers.up.sql")
	down := read(t, "000040_drop_console_secret_managers.down.sql")
	exists := func(t *testing.T, pool *pgxpool.Pool) bool {
		t.Helper()
		var found bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass('public.secret_managers') IS NOT NULL`).Scan(&found); err != nil {
			t.Fatal(err)
		}
		return found
	}
	migrate := func(t *testing.T, pool *pgxpool.Pool, sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("migration: %v", err)
		}
	}

	t.Run("absent", func(t *testing.T) {
		pool, _ := testPool(t)
		migrate(t, pool, up)
		if exists(t, pool) {
			t.Error("the table appeared")
		}
	})

	t.Run("empty", func(t *testing.T) {
		pool, _ := testPool(t)
		migrate(t, pool, down)
		migrate(t, pool, up)
		if exists(t, pool) {
			t.Error("an empty list is kept")
		}
	})

	for _, active := range []bool{true, false} {
		name := "filled"
		if !active {
			name = "filled with an inactive manager"
		}
		t.Run(name, func(t *testing.T) {
			pool, _ := testPool(t)
			migrate(t, pool, down)
			if _, err := pool.Exec(ctx,
				`INSERT INTO secret_managers (name, type, config, is_active) VALUES ('prod', 'vault', '{"token":"SYNTHETIC"}', $1)`,
				active); err != nil {
				t.Fatal(err)
			}
			migrate(t, pool, up)
			if !exists(t, pool) {
				t.Fatal("a filled list is dropped")
			}
			var n int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM secret_managers WHERE name = 'prod' AND config->>'token' = 'SYNTHETIC'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 1 {
				t.Errorf("rows kept = %d, want 1", n)
			}
		})
	}
}
