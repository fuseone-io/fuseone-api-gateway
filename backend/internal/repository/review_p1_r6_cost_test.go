// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/testdb"
)

// Measure the lookup in a publication, including transfer and decoding.
// Only the history of this API grows. Diagnostic, no timing threshold.
func TestReviewP1R6FivePlanLookupCost(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	env := testdb.Env(t, pool, "cost")
	repo := NewApiDeploymentRepository(pool)
	api := uuid.New()
	err := repo.Publish(ctx, env, func(ctx context.Context) error {
		tx := repo.PublicationTx(ctx, env)
		if _, err := tx.Exec(ctx, "CREATE TEMP TABLE plans (LIKE public.plans INCLUDING ALL) ON COMMIT DROP"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO plans (api_definition_id,slug,security,status,name,latest_revision,published_once)
          SELECT $1, 'live-'||n, 'api_key','published','live',1,true FROM generate_series(1,50) n`, api); err != nil {
			return err
		}
		last := 0
		for _, n := range []int{0, 50, 1000, 10000} {
			if _, err := tx.Exec(ctx, `INSERT INTO plans (api_definition_id,slug,security,status,name,latest_revision,published_once,closed_at)
             SELECT $1,'past-'||i,'api_key','closed','past',1,true,now() FROM generate_series($2::int,$3::int) i`, api, last+1, n); err != nil {
				return err
			}
			last = n
			if _, err := tx.Exec(ctx, "ANALYZE plans"); err != nil {
				return err
			}
			// Select real IDs: three live and two closed (all live at zero).
			var ids []uuid.UUID
			want := map[uuid.UUID]bool{}
			rows, err := tx.Query(ctx, `SELECT id,status FROM plans WHERE api_definition_id=$1
                AND (slug IN ('live-1','live-2','live-3') OR
                    ($2::int=0 AND slug IN ('live-4','live-5')) OR
                    ($2::int>0 AND slug IN ('past-1','past-2')))`, api, n)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id uuid.UUID
				var status string
				if err := rows.Scan(&id, &status); err != nil {
					rows.Close()
					return err
				}
				ids = append(ids, id)
				if status == "closed" {
					want[id] = true
				}
			}
			if err := rows.Err(); err != nil {
				return err
			}
			if len(ids) != 5 || (n > 0 && len(want) != 2) {
				t.Fatalf("bad fixture: %d IDs, %d closed", len(ids), len(want))
			}
			for _, scope := range []string{"five", "all"} {
				filter := ids
				if scope == "all" {
					filter = nil
				}
				var samples []time.Duration
				for i := 0; i < 8; i++ {
					start := time.Now()
					closed, err := repo.ClosedPlans(ctx, api, env, filter...)
					elapsed := time.Since(start)
					if err != nil {
						return err
					}
					if scope == "five" && !maps.Equal(closed, want) {
						t.Fatalf("wrong closed IDs: %v, want %v", closed, want)
					}
					if scope == "all" && len(closed) != n {
						t.Fatalf("full read: %d, want %d", len(closed), n)
					}
					if i > 0 {
						samples = append(samples, elapsed)
					}
				}
				slices.Sort(samples)
				t.Logf("50 live, %d closed, %s: median %v, samples %v", n, scope, samples[3], samples)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
