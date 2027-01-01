// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/testdb"
)

// Asked about some plans, ClosedPlans answers for those only, whatever
// the API's history: a promotion asks about the plans its review lists.
func TestClosedPlansAnswersForThePlansAskedAbout(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	env := testdb.Env(t, pool, "closed")
	repo := NewApiDeploymentRepository(pool)
	api := uuid.New()
	err := repo.Publish(ctx, env, func(ctx context.Context) error {
		tx := repo.PublicationTx(ctx, env)
		if _, err := tx.Exec(ctx, "CREATE TEMP TABLE plans (LIKE public.plans INCLUDING ALL) ON COMMIT DROP"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO plans (api_definition_id,slug,security,status,name,latest_revision,published_once,closed_at)
			SELECT $1, 'p'||n, 'api_key', CASE WHEN n % 2 = 0 THEN 'closed' ELSE 'published' END, 'P', 1, true,
				CASE WHEN n % 2 = 0 THEN now() END
			FROM generate_series(1,200) n`, api); err != nil {
			return err
		}
		var asked []uuid.UUID
		rows, err := tx.Query(ctx, `SELECT id FROM plans WHERE slug IN ('p1','p2','p4') ORDER BY slug`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return err
			}
			asked = append(asked, id)
		}
		rows.Close()
		closed, err := repo.ClosedPlans(ctx, api, env, asked...)
		if err != nil {
			return err
		}
		if len(closed) != 2 || closed[asked[0]] || !closed[asked[1]] || !closed[asked[2]] {
			t.Errorf("asked about p1, p2, p4: closed %v", closed)
		}
		all, err := repo.ClosedPlans(ctx, api, env)
		if err != nil {
			return err
		}
		if len(all) != 100 {
			t.Errorf("without plans asked: %d closed, want 100", len(all))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
