// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"github.com/fuseone/api-gateway/internal/database"
	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/migrations"
	"go.uber.org/zap"
	"strings"
	"testing"
)

func TestReviewPlanRollbackKeepsOtherRoleGrants(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Empty(t)
	if err := database.MigrateBefore(ctx, pool, plansMigration); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO roles(name,permissions) VALUES('custom-plans','["plans:read","other:read"]');
 UPDATE roles SET permissions=permissions || '["plans:read"]'::jsonb WHERE name='editor'`); err != nil {
		t.Fatal(err)
	}
	before := rolePermissions(t, pool, "editor")
	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	var edit bool
	if err := pool.QueryRow(ctx, "SELECT permissions ? 'applications:write' FROM roles WHERE name='editor'").Scan(&edit); err != nil {
		t.Fatal(err)
	}
	if !edit {
		t.Error("an existing read grant prevented other grants")
	}
	if err := revertFrom(ctx, pool, plansMigration); err != nil {
		t.Fatal(err)
	}
	if before != rolePermissions(t, pool, "editor") {
		t.Error("down changed preexisting permissions")
	}
	if got := rolePermissions(t, pool, "custom-plans"); got != `["plans:read", "other:read"]` {
		t.Error("down changed custom role")
	}
}

func TestReviewPlanRollbackRefusesActiveAdhesions(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Empty(t)
	if err := database.MigrateBefore(ctx, pool, planProjectionMigration); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO api_definitions(name,definition) VALUES ('active','{}');
 INSERT INTO api_plan_adhesions(api_definition_id,environment_id) SELECT a.id,e.id FROM api_definitions a CROSS JOIN environments e WHERE e.is_default`); err != nil {
		t.Fatal(err)
	}
	down, err := migrations.FS.ReadFile(plansMigration + ".down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), "remove all plan adhesions") {
		t.Fatalf("000069 must refuse its own downgrade with an active adhesion: %v", err)
	}
}
