// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"math"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SetPlanProjectionBudget sets the size a projection may reach, for a test;
// the returned function puts the previous one back.
func SetPlanProjectionBudget(n int) (restore func()) {
	prev := planProjectionBudget
	planProjectionBudget = n
	return func() { planProjectionBudget = prev }
}

// PlanSnapshotBytes is the stored length of env's snapshot as the
// projector measures it.
func PlanSnapshotBytes(ctx context.Context, pool *pgxpool.Pool, env uuid.UUID) (int, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read only
	return planSnapshotBytes(ctx, tx, env, math.MaxInt)
}
