// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/fuseone/api-gateway/internal/testdb"
)

// Diagnostic only. Clone the migrated tables and indexes into one temporary
// session. Exclude setup, network transfer and Go JSON decoding from timings.
func TestReviewP1R3ServedPlanCost(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	exec := func(sql string) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`SET LOCAL temp_buffers = '64MB';
    CREATE TEMP TABLE plans (LIKE public.plans INCLUDING ALL);
    CREATE TEMP TABLE api_deployments (LIKE public.api_deployments INCLUDING ALL);
    CREATE TEMP TABLE api_deployment_plans (LIKE public.api_deployment_plans INCLUDING ALL);
    INSERT INTO plans (api_definition_id,slug,security,status,name,latest_revision,published_once)
        SELECT ('00000000-0000-0000-0000-'||lpad(a::text,12,'0'))::uuid,'gold-'||p,'api_key','published','Gold '||p,1,true
        FROM generate_series(1,500) a,generate_series(1,50) p;
    INSERT INTO api_deployments (api_definition_id,environment_id,auth_mode,plan_settings_snapshot)
        SELECT ('00000000-0000-0000-0000-'||lpad(a::text,12,'0'))::uuid,
        ('11111111-0000-0000-0000-'||lpad(e::text,12,'0'))::uuid,'plans','{}'
        FROM generate_series(1,500) a,generate_series(1,4) e;
    INSERT INTO api_deployment_plans (api_definition_id,api_deployment_id,plan_id,revision)
        SELECT p.api_definition_id,d.id,p.id,1 FROM plans p JOIN api_deployments d USING (api_definition_id);
    ANALYZE plans; ANALYZE api_deployments; ANALYZE api_deployment_plans;`)
	const api = "'00000000-0000-0000-0000-000000000001'"
	const cond = " FROM plans WHERE api_definition_id = " + api + " ORDER BY position, slug"
	const list = "SELECT " + planColumns + ", " + servedColumn + cond
	const oldA = "SELECT " + planColumns + cond
	const oldB = `SELECT dp.plan_id, d.environment_id, dp.revision
        FROM api_deployment_plans dp
        JOIN api_deployments d ON d.id = dp.api_deployment_id
        WHERE d.api_definition_id = ` + api + ` AND d.auth_mode = 'plans'
        ORDER BY dp.plan_id, d.environment_id`
	show := func(sql string) {
		rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE,BUFFERS,TIMING OFF) "+sql)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			t.Log(s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	measure := func(label string, queries ...string) {
		var ms []float64
		for n := 0; n < 8; n++ {
			elapsed := 0.0
			for _, sql := range queries {
				var buf []byte
				if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE,TIMING OFF,FORMAT JSON) "+sql).Scan(&buf); err != nil {
					t.Fatal(err)
				}
				var report []struct {
					Ms float64 `json:"Execution Time"`
				}
				if err := json.Unmarshal(buf, &report); err != nil {
					t.Fatal(err)
				}
				elapsed += report[0].Ms
			}
			if n > 0 {
				ms = append(ms, elapsed)
			}
		}
		slices.Sort(ms)
		t.Logf("%s, median %.3f ms, sorted samples %v", label, ms[len(ms)/2], ms)
	}
	t.Log("500 APIs, 50 plans/API, 4 environments, 100000 pairs, temp_buffers=64MB, 1 warmup + 7 measurements")
	measure("d8df971 both statements", oldA, oldB)
	show(list)
	measure("db8a6c4 one statement", list)
	scoped := strings.Replace(list, "WHERE dp.plan_id = plans.id", "WHERE d.api_definition_id = plans.api_definition_id AND dp.plan_id = plans.id", 1)
	if scoped == list {
		t.Fatal("update the probe for the current servedColumn")
	}
	var equal bool
	if err := tx.QueryRow(ctx, "SELECT (SELECT jsonb_agg(q) FROM ("+list+") q) = (SELECT jsonb_agg(q) FROM ("+scoped+") q)").Scan(&equal); err != nil || !equal {
		t.Fatalf("scoped result differs or could not be compared: %v", err)
	}
	t.Log("scoped query returned the same result")
	show(scoped)
	measure("db8a6c4 with deployment API predicate only", scoped)
	exec("CREATE INDEX review_r3_plan ON api_deployment_plans(plan_id); ANALYZE api_deployment_plans")
	show(list)
	measure("db8a6c4 one statement with a temporary plan_id index", list)
}
