// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"testing"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/database"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// the migration that gives portal subscriptions their own consumers
const portalCredentials = "000063"

// The subscriptions a developer asked for named dev-<username>, which no
// consumer ever was: they become portal subscriptions with a consumer of
// their own and no key yet. The operator's subscriptions stay as they are.
func TestPortalCredentialsUpgrade(t *testing.T) {
	pool, _ := testdb.Empty(t)
	ctx := context.Background()
	if err := database.MigrateBefore(ctx, pool, portalCredentials); err != nil {
		t.Fatal(err)
	}
	var api, developer, admin string
	if err := pool.QueryRow(ctx, `INSERT INTO api_definitions (name, definition) VALUES ('orders', '{}') RETURNING id`).Scan(&api); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, display_name, password_hash, role_id)
		SELECT 'ana', 'ana@example.com', 'Ana', 'x', id FROM roles WHERE name = 'developer' RETURNING id`).Scan(&developer); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE username = 'admin'`).Scan(&admin); err != nil {
		t.Fatal(err)
	}
	var portal, console string
	if err := pool.QueryRow(ctx, `INSERT INTO subscriptions (consumer_username, api_definition_id, plan_id, status, requested_by)
		VALUES ('dev-ana', $1, 'gold', 'active', $2) RETURNING id`, api, developer).Scan(&portal); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO subscriptions (consumer_username, api_definition_id, plan_id, status, requested_by)
		VALUES ('alice', $1, 'gold', 'active', $2) RETURNING id`, api, admin).Scan(&console); err != nil {
		t.Fatal(err)
	}

	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}

	var origin, consumer string
	if err := pool.QueryRow(ctx, `SELECT origin, consumer_username FROM subscriptions WHERE id = $1`, portal).Scan(&origin, &consumer); err != nil {
		t.Fatal(err)
	}
	if origin != "portal" || consumer != "dev-"+portal {
		t.Fatalf("the developer's subscription: origin %q, consumer %q; want portal, dev-%s", origin, consumer, portal)
	}
	var credential string
	var sealed *string
	if err := pool.QueryRow(ctx, `SELECT consumer_username, key_sealed FROM portal_credentials WHERE subscription_id = $1`, portal).Scan(&credential, &sealed); err != nil {
		t.Fatal(err)
	}
	if credential != consumer || sealed != nil {
		t.Fatalf("its credential: consumer %q, key %v; want %q and no key", credential, sealed, consumer)
	}
	if err := pool.QueryRow(ctx, `SELECT origin, consumer_username FROM subscriptions WHERE id = $1`, console).Scan(&origin, &consumer); err != nil {
		t.Fatal(err)
	}
	if origin != "console" || consumer != "alice" {
		t.Fatalf("the operator's subscription: origin %q, consumer %q; want console, alice", origin, consumer)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM portal_credentials WHERE subscription_id = $1`, console).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("the operator's subscription has a portal credential")
	}
}

func TestPortalExistingDisabledDeveloper(t *testing.T) {
	pool, _ := testdb.Empty(t)
	ctx := context.Background()
	if err := database.MigrateBefore(ctx, pool, portalCredentials); err != nil {
		t.Fatal(err)
	}
	var id string
	err := pool.QueryRow(ctx, `WITH api AS (
        INSERT INTO api_definitions (name,definition) VALUES ('orders','{}') RETURNING id
    ), developer AS (
        INSERT INTO users (username,email,display_name,password_hash,role_id,is_active)
        SELECT 'ana','ana@example.com','Ana','x',id,false FROM roles WHERE name='developer' RETURNING id
    )
    INSERT INTO subscriptions (consumer_username,api_definition_id,plan_id,status,requested_by)
    SELECT 'dev-ana',api.id,'gold','active',developer.id FROM api,developer RETURNING id`).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := pool.QueryRow(ctx, "SELECT status FROM subscriptions WHERE id=$1 AND origin='portal'", id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "suspended" {
		t.Fatalf("upgraded with status %q, want suspended", status)
	}
}
