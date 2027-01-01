// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/fuseone/api-gateway/internal/testdb"
)

// planNode is a node of EXPLAIN (FORMAT JSON) output.
type planNode struct {
	Relation string     `json:"Relation Name"`
	Rows     float64    `json:"Actual Rows"`
	Loops    float64    `json:"Actual Loops"`
	Removed  float64    `json:"Rows Removed by Filter"`
	Plans    []planNode `json:"Plans"`
}

// readPairs sums the rows the plan read of the deployment tables, kept or
// filtered out.
func (n planNode) readPairs() float64 {
	total := 0.0
	if n.Relation == "api_deployment_plans" || n.Relation == "api_deployments" {
		total = (n.Rows + n.Removed) * n.Loops
	}
	for _, c := range n.Plans {
		total += c.readPairs()
	}
	return total
}

// Listing one API's plans reads that API's deployments only, however many
// other APIs deploy their plans.
func TestListingAnAPIsPlansReadsOnlyItsOwnDeployments(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The same tables and indexes, filled in this session only.
	if _, err := tx.Exec(ctx, `
		CREATE TEMP TABLE plans (LIKE public.plans INCLUDING ALL);
		CREATE TEMP TABLE api_deployments (LIKE public.api_deployments INCLUDING ALL);
		CREATE TEMP TABLE api_deployment_plans (LIKE public.api_deployment_plans INCLUDING ALL);
		INSERT INTO plans (api_definition_id, slug, security, status, name, latest_revision, published_once)
			SELECT ('00000000-0000-0000-0000-'||lpad(a::text,12,'0'))::uuid, 'p'||n, 'api_key', 'published', 'P', 1, true
			FROM generate_series(1,300) a, generate_series(1,20) n;
		INSERT INTO api_deployments (api_definition_id, environment_id, auth_mode, plan_settings_snapshot)
			SELECT ('00000000-0000-0000-0000-'||lpad(a::text,12,'0'))::uuid,
				('11111111-0000-0000-0000-'||lpad(e::text,12,'0'))::uuid, 'plans', '{}'
			FROM generate_series(1,300) a, generate_series(1,3) e;
		INSERT INTO api_deployment_plans (api_definition_id, api_deployment_id, plan_id, revision)
			SELECT p.api_definition_id, d.id, p.id, 1 FROM plans p JOIN api_deployments d USING (api_definition_id);
		ANALYZE plans; ANALYZE api_deployments; ANALYZE api_deployment_plans;`); err != nil {
		t.Fatal(err)
	}
	var out []byte
	if err := tx.QueryRow(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) SELECT `+planColumns+`, `+servedColumn+
		` FROM plans WHERE api_definition_id = '00000000-0000-0000-0000-000000000001' ORDER BY position, slug`).Scan(&out); err != nil {
		t.Fatal(err)
	}
	var report []struct {
		Plan planNode `json:"Plan"`
	}
	if err := json.Unmarshal(out, &report); err != nil {
		t.Fatal(err)
	}
	// 20 plans in 3 environments: 60 pairs and their deployments. 18,000
	// pairs in all.
	if read := report[0].Plan.readPairs(); read > 1000 {
		t.Fatalf("listing one API's plans read %.0f deployment rows", read)
	}
}
