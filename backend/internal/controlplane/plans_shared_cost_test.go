// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// The cost of a round of variant reads, each stream of an environment
// reading at once as on a notice, with and without sharing: on demand only
// (FUSEONE_VARIANT_COST=subscriptions, FUSEONE_VARIANT_STREAMS=streams).
// The figures are the evidence.
func TestMeasureTheSharedVariantCost(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("FUSEONE_VARIANT_COST"))
	if n <= 0 {
		t.Skip("set FUSEONE_VARIANT_COST to the number of subscriptions")
	}
	streams, _ := strconv.Atoi(os.Getenv("FUSEONE_VARIANT_STREAMS"))
	streams = max(streams, 1)
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	env := testdb.Env(t, pool, "cost")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	id := func(q string, args ...any) uuid.UUID {
		t.Helper()
		var v uuid.UUID
		if err := pool.QueryRow(ctx, q, args...).Scan(&v); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return v
	}
	exec(`UPDATE environments SET plans_offline_window_seconds = 900, plans_window_accepted_at = NOW() WHERE id = $1`, env)
	api := id(`INSERT INTO api_definitions (name, definition) VALUES ('cost-' || gen_random_uuid(), '{}') RETURNING id`)
	owner := id(`INSERT INTO users (username, display_name, role_id)
		SELECT 'cost-' || gen_random_uuid(), 'cost', id FROM roles WHERE name = 'viewer' RETURNING id`)
	plan := id(`INSERT INTO plans (api_definition_id, slug, security, name) VALUES ($1, 'gold', 'api_key', 'gold') RETURNING id`, api)
	exec(`INSERT INTO plan_revisions (plan_id, revision, security, body, body_hash) VALUES ($1, 1, 'api_key', '{}', repeat('a', 64))`, plan)
	exec(`UPDATE plans SET status = 'published' WHERE id = $1`, plan)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // committed below
	var dep uuid.UUID
	if err := tx.QueryRow(ctx, `INSERT INTO api_deployments (api_definition_id, environment_id, auth_mode, definition_snapshot, deployed_at)
		VALUES ($1, $2, 'plans', '{}', NOW()) RETURNING id`, api, env).Scan(&dep); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO api_deployment_plans (api_deployment_id, plan_id, revision) VALUES ($1, $2, 1)`,
		dep, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO api_plan_adhesions (api_definition_id, environment_id) VALUES ($1, $2)`,
		api, env); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO applications (slug, name, owner_id) SELECT 'cost-' || $2::text || '-' || i, 'app', $1
		FROM generate_series(1, $3) i`, owner, env.String()[:8], n)
	exec(`INSERT INTO plan_subscriptions (api_definition_id, plan_id, application_id, environment_id)
		SELECT $1, $2, a.id, $3 FROM applications a WHERE a.slug LIKE 'cost-' || $4::text || '-%'`, api, plan, env, env.String()[:8])
	exec(`UPDATE plan_subscriptions SET status = 'accepted' WHERE plan_id = $1`, plan)
	exec(`INSERT INTO plan_keys (subscription_id, verifier, hint)
		SELECT id, 'sha256:v1:' || encode(sha256(convert_to(id::text, 'UTF8')), 'hex'), 'abcd' FROM plan_subscriptions WHERE plan_id = $1`, plan)
	exec(`INSERT INTO gateway_config_revisions (environment_id) VALUES ($1) ON CONFLICT DO NOTHING`, env)
	repo := repository.NewPlanRepository(pool)
	if _, err := repo.Project(ctx, env); err != nil {
		t.Fatal(err)
	}

	round := func(src PlanSource) (time.Duration, uint64) {
		const rounds = 5
		var total time.Duration
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		for range rounds {
			start := time.Now()
			errs := make(chan error, streams)
			for range streams {
				go func() {
					v, err := src.PlanVariant(ctx, env)
					if err == nil && !v.Complete {
						err = errors.New("variant not complete")
					}
					errs <- err
				}()
			}
			for range streams {
				if err := <-errs; err != nil {
					t.Fatal(err)
				}
			}
			total += time.Since(start)
			// The next round is another notice, past the freshness.
			time.Sleep(20 * time.Millisecond)
		}
		runtime.ReadMemStats(&after)
		return total / rounds, (after.TotalAlloc - before.TotalAlloc) / rounds / 1024
	}
	ownTime, ownAlloc := round(repo)
	sharedTime, sharedAlloc := round(SharedPlans(repo, 10*time.Millisecond))
	fmt.Printf("variant cost: subscriptions=%d streams=%d own: round=%s allocated=%dKiB/round shared: round=%s allocated=%dKiB/round\n",
		n, streams, ownTime.Round(time.Millisecond), ownAlloc, sharedTime.Round(time.Millisecond), sharedAlloc)
}
