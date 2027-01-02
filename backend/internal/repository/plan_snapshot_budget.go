// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// PlanSnapshotBudget is the size, in bytes and inclusive, that the plans
// snapshot of an environment may take: stored, and as the largest message
// a data plane gets (migration 000077).
const PlanSnapshotBudget = 32 << 20

// PlanSnapshotTooLargeCode is the error code of a write refused by the
// budget.
const PlanSnapshotTooLargeCode = "PLAN_SNAPSHOT_TOO_LARGE"

// ErrPlanSnapshotTooLarge: the write would take the environment's plans
// snapshot past its budget. Nothing of it was kept.
var ErrPlanSnapshotTooLarge = errors.New("the plans configuration of this environment would exceed 32 MiB: nothing was changed")

// planSnapshotRefusal tells the database's refusal by the budget.
func planSnapshotRefusal(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23514" && pg.ConstraintName == "plan_snapshot_budget"
}

// IsPlanSnapshotTooLarge tells a write refused by the budget, typed or as
// the database answered it.
func IsPlanSnapshotTooLarge(err error) bool {
	return errors.Is(err, ErrPlanSnapshotTooLarge) || planSnapshotRefusal(err)
}

type snapshotRefusalKey struct{}

// WithSnapshotRefusals marks ctx so that a refusal by the budget of any
// statement run with it is told by SnapshotRefused.
func WithSnapshotRefusals(ctx context.Context) context.Context {
	return context.WithValue(ctx, snapshotRefusalKey{}, new(atomic.Bool))
}

// SnapshotRefused tells whether a statement run with ctx (as marked by
// WithSnapshotRefusals) was refused by the budget.
func SnapshotRefused(ctx context.Context) bool {
	flag, _ := ctx.Value(snapshotRefusalKey{}).(*atomic.Bool)
	return flag != nil && flag.Load()
}

// SnapshotRefusalTracer records, on the context a statement ran with, that
// the budget refused it. The refusal comes when a transaction commits,
// whichever writer it is.
type SnapshotRefusalTracer struct{}

func (SnapshotRefusalTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (SnapshotRefusalTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if planSnapshotRefusal(data.Err) {
		if flag, _ := ctx.Value(snapshotRefusalKey{}).(*atomic.Bool); flag != nil {
			flag.Store(true)
		}
	}
}
