// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"io/fs"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/database"
	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/migrations"
)

const apiTokensMigration = "000066_api_tokens"

func apiTokenSchema(t *testing.T, pool *pgxpool.Pool) (table bool, auditColumns int) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `SELECT to_regclass('api_tokens') IS NOT NULL,
		(SELECT COUNT(*) FROM information_schema.columns WHERE table_name = 'audit_logs'
			AND column_name IN ('api_token_id', 'api_token_name'))`).Scan(&table, &auditColumns)
	if err != nil {
		t.Fatal(err)
	}
	return table, auditColumns
}

func TestAPITokensOnAFreshDatabase(t *testing.T) {
	pool, _ := testdb.Pool(t)
	if table, cols := apiTokenSchema(t, pool); !table || cols != 2 {
		t.Fatalf("api_tokens %v, audit columns %d", table, cols)
	}
	var recorded bool
	if err := pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`,
		apiTokensMigration+".up.sql").Scan(&recorded); err != nil || !recorded {
		t.Fatalf("000066 not recorded: %v", err)
	}
}

// A database that already ran a later migration (000067, released apart)
// still gets 000066, and keeps what the later one made.
func TestAPITokensAfterALaterMigration(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Empty(t)
	if err := database.MigrateBefore(ctx, pool, apiTokensMigration); err != nil {
		t.Fatal(err)
	}
	later, _ := fs.Glob(migrations.FS, "000067_*.up.sql")
	if len(later) == 1 {
		sql, err := migrations.FS.ReadFile(later[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("applying %s: %v", later[0], err)
		}
	} else {
		later = []string{"000067_released_apart.up.sql"}
		if _, err := pool.Exec(ctx, `CREATE TABLE released_apart (id INT)`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, later[0]); err != nil {
		t.Fatal(err)
	}
	var before int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM pg_tables WHERE schemaname = current_schema()`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if table, _ := apiTokenSchema(t, pool); table {
		t.Fatal("api_tokens before 000066")
	}

	// Up to the release with 000066 and 000067 (000068 makes no table): the
	// tables of later migrations are not this test's.
	if err := database.MigrateBefore(ctx, pool, plansMigration); err != nil {
		t.Fatal(err)
	}
	if table, cols := apiTokenSchema(t, pool); !table || cols != 2 {
		t.Fatalf("after the upgrade: api_tokens %v, audit columns %d", table, cols)
	}
	var after int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM pg_tables WHERE schemaname = current_schema()`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before+1 {
		t.Fatalf("%d tables, want the %d there were plus api_tokens", after, before)
	}
	pending, err := database.Pending(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pending {
		if p < plansMigration {
			t.Fatalf("pending after the upgrade: %v", pending)
		}
	}
}

func TestAPITokensDowngradeKeepsTheAuditLog(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	if _, err := pool.Exec(ctx, `INSERT INTO audit_logs (user_id, user_name, action, resource_type, api_token_name)
		SELECT id, username, 'update', 'route', 'terraform' FROM users WHERE username = 'admin'`); err != nil {
		t.Fatal(err)
	}
	down, err := migrations.FS.ReadFile(apiTokensMigration + ".down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(down)); err != nil {
		t.Fatal(err)
	}
	if table, cols := apiTokenSchema(t, pool); table || cols != 0 {
		t.Fatalf("after the downgrade: api_tokens %v, audit columns %d", table, cols)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM audit_logs WHERE resource_type = 'route'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("audit entries after the downgrade: %d %v", n, err)
	}
	// Up again, as the runner would after the down removed its record.
	up, _ := migrations.FS.ReadFile(apiTokensMigration + ".up.sql")
	if _, err := pool.Exec(ctx, string(up)); err != nil {
		t.Fatalf("up after down: %v", err)
	}
}
