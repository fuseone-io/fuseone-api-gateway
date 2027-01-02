// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/database"
	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/migrations"
)

const planProjectionMigration = "000070_plan_projection"

// revertFrom runs the down migrations of `name` and of every migration after
// it, newest first, as a rollback to before `name` would. It stops at the
// first that fails.
func revertFrom(ctx context.Context, pool *pgxpool.Pool, name string) error {
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return err
	}
	var downs []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".down.sql") && e.Name() >= name {
			downs = append(downs, e.Name())
		}
	}
	slices.Sort(downs)
	slices.Reverse(downs)
	for _, d := range downs {
		sql, err := migrations.FS.ReadFile(d)
		if err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			return err
		}
	}
	return nil
}

// The deployment revision of 000070 starts at 1 for every deployment of
// before, changes nothing else, and the migration goes back and comes again.
func TestPlanProjectionUpgradeAndBack(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Empty(t)
	if err := database.MigrateBefore(ctx, pool, planProjectionMigration); err != nil {
		t.Fatal(err)
	}
	seedLegacy(t, pool)
	before := legacyFingerprint(t, pool)
	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	var n, ones int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE revision = 1) FROM api_deployments`).
		Scan(&n, &ones); err != nil {
		t.Fatal(err)
	}
	if n == 0 || ones != n {
		t.Fatalf("%d of %d deployments at revision 1", ones, n)
	}
	if after := legacyFingerprint(t, pool); after != before {
		t.Fatal("000070 changed the legacy model")
	}

	// The budget of 000077 measures deployment revisions: it goes first, and
	// comes back last.
	if err := runMigration(t, pool, snapshotBudgetMigration+".down.sql"); err != nil {
		t.Fatalf("down of %s: %v", snapshotBudgetMigration, err)
	}
	down, err := migrations.FS.ReadFile(planProjectionMigration + ".down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(down)); err != nil {
		t.Fatalf("down: %v", err)
	}
	var cols int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'api_deployments' AND column_name = 'revision'`).
		Scan(&cols); err != nil || cols != 0 {
		t.Fatalf("revision left after the down migration (%d, %v)", cols, err)
	}
	// Deployments are written as before, legacy and plans mode alike.
	if _, err := pool.Exec(ctx, `UPDATE api_deployments SET deployed_at = NOW(), auth_mode = 'plans'`); err != nil {
		t.Fatalf("deployments after the down migration: %v", err)
	}
	up, _ := migrations.FS.ReadFile(planProjectionMigration + ".up.sql")
	if _, err := pool.Exec(ctx, string(up)); err != nil {
		t.Fatalf("up after down: %v", err)
	}
	if err := runMigration(t, pool, snapshotBudgetMigration+".up.sql"); err != nil {
		t.Fatalf("up of %s: %v", snapshotBudgetMigration, err)
	}
}

// Rolling back past 000069 reverts 000070 first; 000069's own down still
// refuses an active adhesion.
func TestPlanProjectionRevertsBefore69(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	seedLegacy(t, pool)
	if err := revertFrom(ctx, pool, plansMigration); err != nil {
		t.Fatalf("revert: %v", err)
	}
	if tables(t, pool, "plans") {
		t.Fatal("plans left")
	}
	if _, err := pool.Exec(ctx, `UPDATE api_deployments SET deployed_at = NOW()`); err != nil {
		t.Fatalf("deployments after reverting: %v", err)
	}
}

// A downgrade cannot discard a deployment's frozen rules while in use.
func TestReviewProjectionDowngradeGuard(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	seedLegacy(t, pool)
	if _, err := pool.Exec(ctx, `UPDATE api_deployments SET auth_mode='plans';
        INSERT INTO api_plan_adhesions(api_definition_id,environment_id)
        SELECT api_definition_id,environment_id FROM api_deployments`); err != nil {
		t.Fatal(err)
	}
	down, err := migrations.FS.ReadFile(planProjectionMigration + ".down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), "remove all plan adhesions") {
		t.Fatalf("000070 downgrade did not protect adhesions: %v", err)
	}
	if _, err = pool.Exec(ctx, "DELETE FROM api_plan_adhesions;UPDATE api_deployments SET auth_mode='legacy'"); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, string(down)); err != nil {
		t.Fatal(err)
	}
	if tables(t, pool, "plan_projection_resources") {
		t.Fatal("private projection left behind")
	}
}

func TestReviewProjectionUpgradeSeedsPendingGeneration(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Empty(t)
	if err := database.MigrateBefore(ctx, pool, planProjectionMigration); err != nil {
		t.Fatal(err)
	}
	seedLegacy(t, pool)
	if _, err := pool.Exec(ctx, `UPDATE api_deployments SET auth_mode='plans';
        INSERT INTO api_plan_adhesions(api_definition_id,environment_id)
        SELECT api_definition_id,environment_id FROM api_deployments`); err != nil {
		t.Fatal(err)
	}
	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	var pending bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM plan_access_generations g JOIN environments e
      ON g.environment_id=e.id WHERE e.is_default AND g.desired>g.materialized)`).Scan(&pending); err != nil || !pending {
		t.Fatal("existing plans-mode deployment not queued")
	}
}
