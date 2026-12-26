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
)

// the migration that drops the older gateway's columns
const legacyColumns = "000054"

func columns(t *testing.T, pool *pgxpool.Pool, table string) map[string]bool {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT column_name FROM information_schema.columns WHERE table_name = $1`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		out[c] = true
	}
	return out
}

// An upgrade keeps every environment and the IDs each API and event API
// holds on the gateway: the ID columns are renamed, not rewritten. Only
// the older gateway's connection columns and settings go.
func TestLegacyColumnsMoveWithTheirData(t *testing.T) {
	pool, _ := testdb.Empty(t)
	ctx := context.Background()
	if err := database.MigrateBefore(ctx, pool, legacyColumns); err != nil {
		t.Fatal(err)
	}
	var env, def, conn string
	if err := pool.QueryRow(ctx, `INSERT INTO environments (name, slug, admin_url, api_key, control_url, metrics_url, color)
		VALUES ('Staging', 'staging', 'http://apisix:9180', 'secret', 'http://apisix:9090', 'http://gw:9091', '#123456')
		RETURNING id`).Scan(&env); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO api_definitions (name, definition, apisix_service_id, apisix_route_ids)
		VALUES ('Orders', '{}', 'svc-1', '["r1","r2"]') RETURNING id`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO api_deployments (api_definition_id, environment_id, apisix_service_id, apisix_route_ids)
		VALUES ($1, $2, 'svc-1', '["r1","r2"]')`, def, env); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO kafka_connections (name, brokers) VALUES ('k', '{localhost:9092}')
		RETURNING id`).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO event_apis (name, slug, kafka_connection_id, topic_name, apisix_route_ids, apisix_plugins)
		VALUES ('Events', 'events', $1, 'orders', '["e1"]', '{"limit-count":{"count":5}}')`, conn); err != nil {
		t.Fatal(err)
	}

	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}

	for table, gone := range map[string][]string{
		"environments":    {"admin_url", "api_key", "control_url"},
		"api_definitions": {"apisix_service_id", "apisix_route_ids"},
		"api_deployments": {"apisix_service_id", "apisix_route_ids"},
		"event_apis":      {"apisix_route_ids", "apisix_plugins"},
	} {
		cols := columns(t, pool, table)
		for _, c := range gone {
			if cols[c] {
				t.Errorf("%s still has %s", table, c)
			}
		}
	}
	var name, slug, metrics, color string
	if err := pool.QueryRow(ctx, `SELECT name, slug, metrics_url, color FROM environments WHERE id = $1`, env).
		Scan(&name, &slug, &metrics, &color); err != nil {
		t.Fatal(err)
	}
	if name != "Staging" || slug != "staging" || metrics != "http://gw:9091" || color != "#123456" {
		t.Errorf("environment %s %s %s %s", name, slug, metrics, color)
	}
	var svc, routes string
	if err := pool.QueryRow(ctx, `SELECT service_id, route_ids::text FROM api_definitions WHERE id = $1`, def).Scan(&svc, &routes); err != nil {
		t.Fatal(err)
	}
	if svc != "svc-1" || routes != `["r1", "r2"]` {
		t.Errorf("api definition: service %q routes %s", svc, routes)
	}
	if err := pool.QueryRow(ctx, `SELECT service_id, route_ids::text FROM api_deployments WHERE environment_id = $1`, env).Scan(&svc, &routes); err != nil {
		t.Fatal(err)
	}
	if svc != "svc-1" || routes != `["r1", "r2"]` {
		t.Errorf("deployment: service %q routes %s", svc, routes)
	}
	var plugins string
	if err := pool.QueryRow(ctx, `SELECT route_ids::text, plugins::text FROM event_apis WHERE slug = 'events'`).Scan(&routes, &plugins); err != nil {
		t.Fatal(err)
	}
	if routes != `["e1"]` || plugins != `{"limit-count": {"count": 5}}` {
		t.Errorf("event api: routes %s plugins %s", routes, plugins)
	}
	var settings int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM system_settings WHERE key = 'apisix'`).Scan(&settings); err != nil {
		t.Fatal(err)
	}
	if settings != 0 {
		t.Error("the older gateway's settings are still there")
	}
}
