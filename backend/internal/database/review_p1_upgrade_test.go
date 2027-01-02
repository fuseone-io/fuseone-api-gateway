// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"github.com/fuseone/api-gateway/internal/database"
	"github.com/fuseone/api-gateway/internal/testdb"
	"go.uber.org/zap"
	"os"
	"testing"
)

// Use the released 000067, not the text edited by the series.
func TestReviewP1UpgradeFromOriginal68(t *testing.T) {
	dir := os.Getenv("P1_MIGRATIONS_68")
	if dir == "" {
		t.Skip("P1_MIGRATIONS_68 must contain the migrations from b4cafe0")
	}
	ctx := context.Background()
	pool, _ := testdb.Empty(t)
	if err := database.MigrateFS(ctx, pool, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	if leaseColumn(t, pool) || tables(t, pool, "plans") {
		t.Fatal("expected the original 000068")
	}
	seedLegacy(t, pool)
	before := legacyFingerprint(t, pool)
	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	if !leaseColumn(t, pool) || !tables(t, pool, plansTables...) {
		t.Fatal("schema incomplete after the upgrade")
	}
	if legacyFingerprint(t, pool) != before {
		t.Fatal("legacy data changed")
	}
}
