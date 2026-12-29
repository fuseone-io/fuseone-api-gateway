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

// A webhook consumes from the broker without any public route. The old
// deployer stored JSON null for a nil slice of route IDs. The down
// migration and newer deployments can store [] instead.
func TestEventAPIUpgradeKeepsActiveWebhooksWithoutRoutes(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Empty(t)
	if err := database.MigrateBefore(ctx, pool, eventAPIDeployments); err != nil {
		t.Fatal(err)
	}
	testdb.Env(t, pool, "also-available")
	_, err := pool.Exec(ctx, `
 WITH k AS (INSERT INTO kafka_connections(name,brokers) VALUES('k','{k:9092}') RETURNING id)
 INSERT INTO event_apis (name,slug,topic_name,kafka_connection_id,status,webhook_enabled,
     rest_produce,rest_consume,sse_enabled,websocket_enabled,route_ids,deployed_at,deployed_by)
 SELECT slug,slug,slug,k.id,state,true,false,false,false,false,ids::jsonb,
     '2026-01-01T01:00:00Z'::timestamptz,(SELECT id FROM users LIMIT 1)
 FROM k CROSS JOIN (VALUES ('old','active','null'),('empty','active','[]'),('off','draft','[]')) v(slug,state,ids)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.RunMigrations(ctx, pool, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	var preserved, drafts int
	err = pool.QueryRow(ctx, `SELECT
   count(*) FILTER (WHERE a.slug IN ('old','empty') AND a.status='active' AND e.is_default AND d.route_ids='[]'
      AND d.deployed_at=a.deployed_at AND d.deployed_by=a.deployed_by AND d.snapshot->>'slug'=a.slug),
   count(*) FILTER (WHERE a.slug='off' AND a.status='draft' AND d.id IS NULL)
   FROM event_apis a LEFT JOIN event_api_deployments d ON a.id=d.event_api_id
   LEFT JOIN environments e ON e.id=d.environment_id`).Scan(&preserved, &drafts)
	if err != nil || preserved != 2 || drafts != 1 {
		t.Fatalf("active webhooks preserved %d/2, drafts unchanged %d/1 (%v)", preserved, drafts, err)
	}
}
