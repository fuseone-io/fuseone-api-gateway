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
)

// Before 45 all environments ran on APISIX. A refusal must leave the
// previous release able to write both HTTP and AI metrics.
func TestRefuseUpgradeBeforeEngineColumn(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Empty(t)
	if err := database.MigrateBefore(ctx, pool, "000045"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "DROP TABLE IF EXISTS schema_fresh_install"); err != nil {
		t.Fatal(err)
	}
	// an environment as a release before 000054 made it
	if _, err := pool.Exec(ctx, `INSERT INTO environments (name, slug, admin_url) VALUES ('staging', 'staging', '')`); err != nil {
		t.Fatal(err)
	}
	err := database.RunMigrations(ctx, pool, zap.NewNop())
	if err == nil || !strings.Contains(err.Error(), "default") || !strings.Contains(err.Error(), "staging") || !strings.Contains(err.Error(), "Moving off APISIX") {
		t.Fatalf("expected a refusal with both slugs and instructions, got %v", err)
	}
	for _, version := range []string{"000045", "000052", "000053"} {
		if applied(t, pool, version) {
			t.Errorf("committed %s despite refusing the upgrade", version)
		}
	}
	for _, q := range []string{
		`INSERT INTO metrics_1m(ts,route_id,consumer_name,requests_total) VALUES(now(),'42','c',1)
        ON CONFLICT(ts,route_id,consumer_name) DO UPDATE SET requests_total=EXCLUDED.requests_total`,
		`INSERT INTO ai_token_metrics_1m(ts,route_id,consumer_name,provider,model,prompt_tokens) VALUES(now(),'42','c','demo','test',1)
        ON CONFLICT(ts,route_id,consumer_name,provider,model) DO UPDATE SET prompt_tokens=EXCLUDED.prompt_tokens`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Errorf("previous release cannot write metrics: %v", err)
		}
	}
}

// Before 13 the single APISIX environment was implicit. Refusing an
// upgrade must leave that release's schema untouched too.
func TestRefuseUpgradeBeforeEnvironmentTable(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Empty(t)
	if err := database.MigrateBefore(ctx, pool, "000013"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "DROP TABLE IF EXISTS schema_fresh_install"); err != nil {
		t.Fatal(err)
	}
	err := database.RunMigrations(ctx, pool, zap.NewNop())
	if err == nil || !strings.Contains(err.Error(), "default") || !strings.Contains(err.Error(), "Moving off APISIX") {
		t.Fatalf("expected instructions about the implicit default, got %v", err)
	}
	if applied(t, pool, "000013") || applied(t, pool, "000052") {
		t.Fatal("refusal committed migrations")
	}
}

// A real interruption can occur on either side of 13 or 45.
func TestFreshInstallResumesAtEnvironmentBoundaries(t *testing.T) {
	for _, before := range []string{"000013", "000014", "000045", "000046"} {
		t.Run(before, func(t *testing.T) {
			ctx := context.Background()
			pool, _ := testdb.Empty(t)
			if err := database.MigrateBefore(ctx, pool, before); err != nil {
				t.Fatal(err)
			}
			if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
				t.Fatal(err)
			}
			if got := engines(t, pool); got != "default=fuseone-gw" || marker(t, pool) != 0 {
				t.Fatalf("after restart: %q", got)
			}
		})
	}
}

// A fresh-install mark authorizes only the untouched seed. Another
// environment or an edited default must stop the upgrade before 45.
func TestPreEngineMarkOnlyCoversSeed(t *testing.T) {
	for _, tc := range []struct{ name, sql, slug string }{
		{"extra", "INSERT INTO environments(name,slug,admin_url) VALUES ('stage','stage','')", "stage"},
		{"edited", "UPDATE environments SET updated_at = created_at + interval '1 hour'", "default"},
		{"empty_mark", "DELETE FROM schema_fresh_install", "default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pool, _ := testdb.Empty(t)
			if err := database.MigrateBefore(ctx, pool, "000045"); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, tc.sql); err != nil {
				t.Fatal(err)
			}
			err := database.RunMigrations(ctx, pool, zap.NewNop())
			if err == nil || !strings.Contains(err.Error(), tc.slug) || applied(t, pool, "000045") {
				t.Fatalf("expected refusal before 45 naming %q, got %v", tc.slug, err)
			}
		})
	}
}
