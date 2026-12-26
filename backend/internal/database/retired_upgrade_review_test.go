// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/database"
	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/migrations"
)

// A previous release can resume a failed install, serve the default on
// APISIX, and leave the mark untouched. Timestamps still match the seed.
func TestReviewInterruptedInstallUsedByPreviousRelease(t *testing.T) {
	pool, _ := testdb.Empty(t)
	ctx := context.Background()
	if err := database.MigrateBefore(ctx, pool, "000045"); err != nil {
		t.Fatal(err)
	}
	// Use the previous release's migration verbatim. Once that release
	// starts, APISIX edits need not change the default's timestamps.
	const engine = "000045_environment_engine.up.sql"
	sql, err := migrations.FS.ReadFile(engine)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(sql)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO schema_migrations(version) VALUES ($1)", engine); err != nil {
		t.Fatal(err)
	}
	if err := database.MigrateBefore(ctx, pool, retire); err != nil {
		t.Fatal(err)
	}
	if got := engines(t, pool); got != "default=apisix" {
		t.Fatalf("setup: %s", got)
	}
	err = database.RunMigrations(ctx, pool, zap.NewNop())
	if err == nil || !strings.Contains(err.Error(), "default") || engines(t, pool) != "default=apisix" || applied(t, pool, retire) {
		t.Fatalf("expected refusal leaving the old default untouched, got %q, err=%v", engines(t, pool), err)
	}
}

func TestReviewResumeImmediatelyBeforeRetirement(t *testing.T) {
	pool, _ := testdb.Empty(t)
	ctx := context.Background()
	if err := database.MigrateBefore(ctx, pool, retire); err != nil {
		t.Fatal(err)
	}
	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	if got := engines(t, pool); got != "default=fuseone-gw" || marker(t, pool) != 0 {
		t.Fatalf("resume: %s", got)
	}
}

func TestReviewRefusalTellsOperatorHowToMove(t *testing.T) {
	pool := legacy(t, "apisix")
	err := database.RunMigrations(context.Background(), pool, zap.NewNop())
	if err == nil || !strings.Contains(err.Error(), "Moving off APISIX") {
		t.Fatalf("missing instructions in the logged error: %v", err)
	}
}

// Before #108 a writer still relies on the original conflict target.
func TestReviewRefusedUpgradeFrom51KeepsPreviousMetricsWriter(t *testing.T) {
	if _, err := migrations.FS.ReadFile("000052_metrics_environment.up.sql"); err != nil {
		t.Skip("needs #108")
	}
	pool, _ := testdb.Empty(t)
	ctx := context.Background()
	if err := database.MigrateBefore(ctx, pool, "000052"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "DROP TABLE IF EXISTS schema_fresh_install; UPDATE environments SET engine='apisix'"); err != nil {
		t.Fatal(err)
	}
	err := database.RunMigrations(ctx, pool, zap.NewNop())
	if err == nil || !strings.Contains(err.Error(), "default") {
		t.Fatalf("upgrade should block: %v", err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO metrics_1m(ts,route_id,consumer_name,requests_total) VALUES (now(),'42','c',1) ON CONFLICT(ts,route_id,consumer_name) DO UPDATE SET requests_total=EXCLUDED.requests_total"); err != nil {
		t.Fatalf("previous release cannot write after refusal: %v", err)
	}
}
