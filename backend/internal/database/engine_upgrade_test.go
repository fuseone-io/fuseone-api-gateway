// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/database"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// the migration that retires the apisix engine
const retire = "000053"

func engines(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT slug || '=' || engine FROM environments ORDER BY slug`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func applied(t *testing.T, pool *pgxpool.Pool, prefix string) bool {
	t.Helper()
	var ok bool
	if err := pool.QueryRow(context.Background(),
		`SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version LIKE $1 || '%')`, prefix).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func marker(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	ctx := context.Background()
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('schema_fresh_install') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if !exists {
		return 0
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_fresh_install`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A new database starts with its default environment on fuseone-gw, and
// the engine can be nothing else.
func TestFreshInstallStartsOnFuseoneGW(t *testing.T) {
	pool, _ := testdb.Empty(t)
	ctx := context.Background()
	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	if got := engines(t, pool); got != "default=fuseone-gw" {
		t.Errorf("environments %q, want default=fuseone-gw", got)
	}
	if n := marker(t, pool); n != 0 {
		t.Errorf("%d fresh-install marks left, want it consumed", n)
	}
	var engine string
	if err := pool.QueryRow(ctx, `INSERT INTO environments (name, slug, admin_url) VALUES ('s','s','') RETURNING engine`).Scan(&engine); err != nil || engine != "fuseone-gw" {
		t.Errorf("a new environment: engine %q, %v; want fuseone-gw", engine, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE environments SET engine = 'apisix'`); err == nil {
		t.Error("an environment could be set to apisix")
	}
}

// Two replicas starting on a new database at once: one migrates, the
// other waits and finds nothing left to do.
func TestFreshInstallWithTwoRunnersAtOnce(t *testing.T) {
	pool, _ := testdb.Empty(t)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = database.RunMigrations(context.Background(), pool, zap.NewNop())
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := engines(t, pool); got != "default=fuseone-gw" {
		t.Errorf("environments %q, want default=fuseone-gw", got)
	}
}

// A first install stopped halfway is still a new database when it
// resumes.
func TestInterruptedFreshInstallResumes(t *testing.T) {
	pool, _ := testdb.Empty(t)
	ctx := context.Background()
	if err := database.MigrateBefore(ctx, pool, "000020"); err != nil {
		t.Fatal(err)
	}
	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	if got := engines(t, pool); got != "default=fuseone-gw" {
		t.Errorf("environments %q, want default=fuseone-gw", got)
	}
}

// legacy is a database of an earlier release (migrated before 000053,
// no fresh-install mark) with a second environment.
func legacy(t *testing.T, engine string) *pgxpool.Pool {
	t.Helper()
	pool, _ := testdb.Empty(t)
	ctx := context.Background()
	if err := database.MigrateBefore(ctx, pool, retire); err != nil {
		t.Fatal(err)
	}
	// what an earlier release left: no mark, environments made long ago
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS schema_fresh_install`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO environments (name, slug, admin_url, engine) VALUES ('Staging', 'staging', '', $1)`, engine); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE environments SET engine = $1, created_at = now() - interval '90 days'`, engine); err != nil {
		t.Fatal(err)
	}
	return pool
}

// An upgrade with environments still on APISIX stops, names them and
// changes nothing.
func TestUpgradeRefusesEnvironmentsOnAPISIX(t *testing.T) {
	pool := legacy(t, "apisix")
	err := database.RunMigrations(context.Background(), pool, zap.NewNop())
	if err == nil {
		t.Fatal("upgrade went through with environments on apisix")
	}
	for _, slug := range []string{"default", "staging"} {
		if !strings.Contains(err.Error(), slug) {
			t.Errorf("error %q does not name %s", err, slug)
		}
	}
	if got := engines(t, pool); got != "default=apisix staging=apisix" {
		t.Errorf("environments %q, want them untouched", got)
	}
	if applied(t, pool, retire) {
		t.Error("the migration is recorded as applied")
	}
}

// An installation already moved to fuseone-gw upgrades.
func TestUpgradeOfAnInstallationOnFuseoneGW(t *testing.T) {
	pool := legacy(t, "fuseone-gw")
	if err := database.RunMigrations(context.Background(), pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	if got := engines(t, pool); got != "default=fuseone-gw staging=fuseone-gw" {
		t.Errorf("environments %q", got)
	}
}

// A mark left behind never converts environments it did not see made.
func TestStaleMarkDoesNotConvertALegacyEnvironment(t *testing.T) {
	pool := legacy(t, "apisix")
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `CREATE TABLE schema_fresh_install (started_at TIMESTAMPTZ NOT NULL DEFAULT now());
		INSERT INTO schema_fresh_install DEFAULT VALUES`); err != nil {
		t.Fatal(err)
	}
	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err == nil {
		t.Fatal("a stale mark let the upgrade convert a legacy environment")
	}
	if got := engines(t, pool); got != "default=apisix staging=apisix" {
		t.Errorf("environments %q, want them untouched", got)
	}
}

// An empty migration history over application tables is not a new
// database.
func TestAppTablesWithoutHistoryAreNotAFreshInstall(t *testing.T) {
	pool := legacy(t, "apisix")
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DELETE FROM schema_migrations`); err != nil {
		t.Fatal(err)
	}
	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err == nil {
		t.Fatal("tables without history were taken for a new database")
	}
	if n := marker(t, pool); n != 0 {
		t.Errorf("%d fresh-install marks made over existing tables", n)
	}
}
