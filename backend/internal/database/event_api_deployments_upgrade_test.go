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

// the migration that keeps an Event API's deployment per environment
const eventAPIDeployments = "000061"

// The upgrade finds each Event API's routes in every environment's
// configuration by their label, the ones an earlier deploy to another
// environment lost track of included, and records one deployment per
// environment. An Event API is active while it is deployed somewhere.
func TestEventAPIDeploymentsUpgrade(t *testing.T) {
	pool, _ := testdb.Empty(t)
	ctx := context.Background()
	if err := database.MigrateBefore(ctx, pool, eventAPIDeployments); err != nil {
		t.Fatal(err)
	}
	staging, prod := testdb.Env(t, pool, "staging"), testdb.Env(t, pool, "prod")
	var conn string
	if err := pool.QueryRow(ctx, `INSERT INTO kafka_connections (name, brokers) VALUES ('k', '{k:9092}') RETURNING id`).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	insert := func(slug, status string) string {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO event_apis (name, slug, kafka_connection_id, topic_name, status, route_ids, deployed_at,
			plugins, context_path, rest_consume)
			VALUES ($1, $1, $2, $1, $3, '["r-last"]', CASE WHEN $3 = 'active' THEN '2026-12-01T10:00:00Z'::timestamptz END,
			'{"key-auth": {}}', '/events', true) RETURNING id`, slug, conn, status).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	orders, audit, draft := insert("orders", "active"), insert("audit", "active"), insert("draft", "draft")
	route := func(env any, id, api string) {
		if _, err := pool.Exec(ctx, `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
			VALUES ($1, 'routes', $2, jsonb_build_object('uri', '/x', 'labels', jsonb_build_object('_fuseone_event_api', $3::text)), 1)`,
			env, id, api); err != nil {
			t.Fatal(err)
		}
	}
	// orders was deployed to staging, then to prod: staging's routes were
	// left behind. audit's routes are gone.
	route(staging, "s-2", orders)
	route(staging, "s-1", orders)
	route(prod, "p-1", orders)
	if _, err := pool.Exec(ctx, `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
		VALUES ($1, 'routes', 'other', '{"uri": "/other"}', 1)`, prod); err != nil {
		t.Fatal(err)
	}

	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}

	// The snapshot is what the routes are built from.
	const snapshot = `{"slug": "orders", "plugins": {"key-auth": {}}, "context_path": "/events", "rest_produce": true,
		"rest_consume": true, "sse_enabled": true, "websocket_enabled": false}`
	type deployment struct {
		env, routes, at string
		snapshot        bool
	}
	rows, err := pool.Query(ctx, `SELECT environment_id::text, route_ids::text, deployed_at::text, snapshot = $2::jsonb
		FROM event_api_deployments WHERE event_api_id = $1 ORDER BY route_ids::text`, orders, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var got []deployment
	for rows.Next() {
		var d deployment
		if err := rows.Scan(&d.env, &d.routes, &d.at, &d.snapshot); err != nil {
			t.Fatal(err)
		}
		got = append(got, d)
	}
	if len(got) != 2 || got[0].env != prod.String() || got[0].routes != `["p-1"]` ||
		got[1].env != staging.String() || got[1].routes != `["s-1", "s-2"]` ||
		!got[0].snapshot || !got[1].snapshot || got[0].at != "2026-12-01 10:00:00+00" {
		t.Fatalf("orders deployments %+v", got)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM event_api_deployments WHERE event_api_id IN ($1, $2)`, audit, draft).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d deployments of the Event APIs without routes (%v)", n, err)
	}
	status := func(id string) string {
		var s string
		if err := pool.QueryRow(ctx, `SELECT status FROM event_apis WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if status(orders) != "active" || status(audit) != "draft" || status(draft) != "draft" {
		t.Fatalf("status orders %s audit %s draft %s", status(orders), status(audit), status(draft))
	}

	// The status follows the deployments, an environment's removal included.
	if _, err := pool.Exec(ctx, `DELETE FROM event_api_deployments WHERE event_api_id = $1 AND environment_id = $2`, orders, prod); err != nil {
		t.Fatal(err)
	}
	if status(orders) != "active" {
		t.Fatalf("deployed to staging: %s", status(orders))
	}
	if _, err := pool.Exec(ctx, `DELETE FROM environments WHERE id = $1`, staging); err != nil {
		t.Fatal(err)
	}
	if status(orders) != "draft" {
		t.Fatalf("deployed nowhere: %s", status(orders))
	}
	if _, err := pool.Exec(ctx, `INSERT INTO event_api_deployments (event_api_id, environment_id, snapshot) VALUES ($1, $2, '{}')`, draft, prod); err != nil {
		t.Fatal(err)
	}
	if status(draft) != "active" {
		t.Fatalf("deployed: %s", status(draft))
	}
	// A deployed Event API is not deleted with its routes in place.
	if _, err := pool.Exec(ctx, `DELETE FROM event_apis WHERE id = $1`, draft); err == nil {
		t.Fatal("a deployed Event API was deleted")
	}
}
