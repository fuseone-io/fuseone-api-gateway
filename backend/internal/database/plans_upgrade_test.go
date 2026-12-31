// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/database"
	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/migrations"
)

const plansMigration = "000069_api_plans"

var plansTables = []string{"applications", "plans", "plan_revisions", "api_plan_settings", "plan_subscriptions",
	"plan_keys", "plan_access_generations", "api_deployment_plans", "promotion_plan_revisions", "api_plan_adhesions"}

// legacyFingerprint digests the legacy model as it was before 000069:
// subscriptions, offered plans, portal credentials, consumers and consumer
// groups, deployments (their columns of before) and roles.
func legacyFingerprint(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var s string
	err := pool.QueryRow(context.Background(), `SELECT md5(concat_ws('|',
		(SELECT string_agg(to_jsonb(x)::text, ',' ORDER BY x.id) FROM subscriptions x),
		(SELECT string_agg(to_jsonb(x)::text, ',' ORDER BY x.api_definition_id, x.plan_id) FROM api_plans x),
		(SELECT string_agg(to_jsonb(x)::text, ',' ORDER BY x.subscription_id) FROM portal_credentials x),
		(SELECT string_agg(to_jsonb(x)::text, ',' ORDER BY x.environment_id, x.kind, x.resource_id)
			FROM gateway_resources x WHERE kind IN ('consumers', 'consumer_groups')),
		(SELECT string_agg((to_jsonb(x) - 'auth_mode')::text, ',' ORDER BY x.id) FROM api_deployments x),
		(SELECT string_agg(name || permissions::text, ',' ORDER BY name) FROM roles WHERE name NOT IN ('editor', 'viewer'))))`).Scan(&s)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func seedLegacy(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	for _, sql := range []string{
		`INSERT INTO api_definitions (name, definition) VALUES ('orders', '{}')`,
		`INSERT INTO users (username, email, display_name, password_hash, role_id)
			SELECT 'ana', 'ana@example.com', 'Ana', 'x', id FROM roles WHERE name = 'developer'`,
		`INSERT INTO api_plans (api_definition_id, plan_id) SELECT id, 'gold' FROM api_definitions`,
		`INSERT INTO subscriptions (consumer_username, api_definition_id, plan_id, status, requested_by, origin)
			SELECT 'dev-x', a.id, 'gold', 'active', u.id, 'portal' FROM api_definitions a, users u WHERE u.username = 'ana'`,
		`INSERT INTO subscriptions (consumer_username, api_definition_id, plan_id, status, requested_by)
			SELECT 'alice', a.id, 'gold', 'pending', u.id FROM api_definitions a, users u WHERE u.username = 'admin'`,
		`INSERT INTO api_deployments (api_definition_id, environment_id, sync_status)
			SELECT a.id, e.id, 'synced' FROM api_definitions a, environments e WHERE e.is_default`,
		`INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
			SELECT id, 'consumer_groups', 'gold', '{"id":"gold","plugins":{}}', 1 FROM environments WHERE is_default`,
		`INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
			SELECT id, 'consumers', 'alice', '{"username":"alice","group_id":"gold"}', 1 FROM environments WHERE is_default`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

func rolePermissions(t *testing.T, pool *pgxpool.Pool, role string) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(context.Background(), `SELECT permissions::text FROM roles WHERE name = $1`, role).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// [A21] An upgrade from 000068 adds plans beside the legacy model and
// changes none of it: same subscriptions, offers, credentials, consumers,
// groups and deployments, every deployment in legacy mode.
func TestPlansUpgradeFrom68KeepsTheLegacyModel(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Empty(t)
	if err := database.MigrateBefore(ctx, pool, plansMigration); err != nil {
		t.Fatal(err)
	}
	if tables(t, pool, "plans") {
		t.Fatal("plans before 000069")
	}
	seedLegacy(t, pool)
	before := legacyFingerprint(t, pool)
	editor := rolePermissions(t, pool, "editor")

	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	if !tables(t, pool, plansTables...) {
		t.Fatal("plans tables missing after the upgrade")
	}
	if after := legacyFingerprint(t, pool); after != before {
		t.Fatal("the upgrade changed the legacy model")
	}
	var legacy, all int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FILTER (WHERE auth_mode = 'legacy'), COUNT(*) FROM api_deployments`).Scan(&legacy, &all); err != nil {
		t.Fatal(err)
	}
	if all == 0 || legacy != all {
		t.Fatalf("%d of %d deployments legacy", legacy, all)
	}
	var adhesions, windows int
	if err := pool.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM api_plan_adhesions),
		(SELECT COUNT(*) FROM environments WHERE plans_offline_window_seconds IS NOT NULL)`).Scan(&adhesions, &windows); err != nil {
		t.Fatal(err)
	}
	if adhesions != 0 || windows != 0 {
		t.Fatalf("the upgrade made %d adhesions and accepted %d offline windows", adhesions, windows)
	}
	if got := rolePermissions(t, pool, "editor"); got == editor {
		t.Fatal("editors got no plan permissions")
	}
	pending, err := database.Pending(ctx, pool)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending after the upgrade: %v %v", pending, err)
	}
}

// Editors edit plans and applications; deciding subscriptions and handling
// keys are not theirs, nor a viewer's.
func TestPlansPermissionsOfTheSystemRoles(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	has := func(role, perm string) bool {
		var ok bool
		if err := pool.QueryRow(ctx, `SELECT permissions ? $2 FROM roles WHERE name = $1`, role, perm).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	for perm, want := range map[string][2]bool{
		"plans:read": {true, true}, "plans:write": {true, false},
		"applications:read": {true, true}, "applications:write": {true, false},
		"plan_subscriptions:read": {true, true}, "plan_subscriptions:write": {false, false},
		"plan_keys:write": {false, false},
	} {
		if has("editor", perm) != want[0] || has("viewer", perm) != want[1] {
			t.Errorf("%s: editor %v viewer %v, want %v", perm, has("editor", perm), has("viewer", perm), want)
		}
	}
}

// The down migration removes 000069 alone, legacy untouched, and the up
// migration applies again.
func TestPlansMigrationGoesBackAndComesAgain(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	seedLegacy(t, pool)
	if _, err := pool.Exec(ctx, `
		INSERT INTO applications (slug, name, owner_id) SELECT 'app', 'app', id FROM users WHERE username = 'admin';
		INSERT INTO plans (api_definition_id, slug, security, name) SELECT id, 'pro', 'api_key', 'Pro' FROM api_definitions;
		UPDATE api_deployments SET auth_mode = 'plans'`); err != nil {
		t.Fatal(err)
	}
	before := legacyFingerprint(t, pool)
	editor := rolePermissions(t, pool, "editor")

	down, err := migrations.FS.ReadFile(plansMigration + ".down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(down)); err != nil {
		t.Fatalf("down: %v", err)
	}
	for _, n := range plansTables {
		if tables(t, pool, n) {
			t.Fatalf("%s after the down migration", n)
		}
	}
	var cols int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND column_name IN ('auth_mode', 'plans_offline_window_seconds',
			'plans_window_accepted_by', 'plans_window_accepted_at')`).Scan(&cols); err != nil || cols != 0 {
		t.Fatalf("%d columns of 000069 left (%v)", cols, err)
	}
	if got := legacyFingerprint(t, pool); got != before {
		t.Fatal("the down migration changed the legacy model")
	}
	if got := rolePermissions(t, pool, "editor"); got == editor {
		t.Fatal("the down migration left the plan permissions")
	}
	// Users can still be changed and deleted: no trigger of 000069 is left.
	if _, err := pool.Exec(ctx, `UPDATE users SET is_active = FALSE WHERE username = 'ana'; DELETE FROM users WHERE username = 'ana'`); err != nil {
		t.Fatalf("users after the down migration: %v", err)
	}

	up, _ := migrations.FS.ReadFile(plansMigration + ".up.sql")
	if _, err := pool.Exec(ctx, string(up)); err != nil {
		t.Fatalf("up after down: %v", err)
	}
	if !tables(t, pool, plansTables...) {
		t.Fatal("tables missing after up again")
	}
}
