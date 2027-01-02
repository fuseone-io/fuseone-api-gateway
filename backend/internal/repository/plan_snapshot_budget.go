// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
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

// Capacity levels of an environment's plans snapshot.
const (
	CapacityOK      = "ok"      // under 80% of the budget
	CapacityWarning = "warning" // 80% or more
	CapacityFull    = "full"    // at the budget or over it: growth is refused
)

// SnapshotCapacity is what an environment's plans snapshot measured last:
// at its last write that could make it larger, or its last projection.
type SnapshotCapacity struct {
	StoredBytes  int64     `json:"stored_bytes"`
	MessageBytes int64     `json:"message_bytes"`
	BudgetBytes  int64     `json:"budget_bytes"`
	MeasuredAt   time.Time `json:"measured_at"`
}

// used is the larger of both sizes, which the budget holds.
func (c SnapshotCapacity) used() int64 { return max(c.StoredBytes, c.MessageBytes) }

// FreeBytes is what growth may still take (0 at or over the budget).
func (c SnapshotCapacity) FreeBytes() int64 { return max(c.BudgetBytes-c.used(), 0) }

// Utilization is the fraction of the budget taken, 1 or more when full.
func (c SnapshotCapacity) Utilization() float64 {
	if c.BudgetBytes == 0 {
		return 0
	}
	return float64(c.used()) / float64(c.BudgetBytes)
}

// Level is CapacityOK, CapacityWarning or CapacityFull.
func (c SnapshotCapacity) Level() string {
	switch {
	case c.used() >= c.BudgetBytes:
		return CapacityFull
	case c.used()*5 >= c.BudgetBytes*4:
		return CapacityWarning
	}
	return CapacityOK
}

// Reason names the size closest to the budget: "message" (what a data
// plane receives) or "stored".
func (c SnapshotCapacity) Reason() string {
	if c.MessageBytes >= c.StoredBytes {
		return "message"
	}
	return "stored"
}

// SnapshotCapacity reads env's capacity. An environment never measured
// has none: zero sizes, a zero time.
func (r *PlanRepository) SnapshotCapacity(ctx context.Context, env uuid.UUID) (SnapshotCapacity, error) {
	c := SnapshotCapacity{BudgetBytes: PlanSnapshotBudget}
	err := r.pool.QueryRow(ctx, `SELECT stored_bytes, message_bytes, checked_at FROM plan_snapshot_capacity
		WHERE environment_id = $1`, env).Scan(&c.StoredBytes, &c.MessageBytes, &c.MeasuredAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, nil
	}
	return c, err
}

// ProjectionInput is what env's projection is made from: its desired
// access generation and its configuration revision, each 0 when absent.
func (r *PlanRepository) ProjectionInput(ctx context.Context, env uuid.UUID) (desired, revision int64, err error) {
	err = r.pool.QueryRow(ctx, `SELECT COALESCE((SELECT desired FROM plan_access_generations WHERE environment_id = $1), 0),
		COALESCE((SELECT revision FROM gateway_config_revisions WHERE environment_id = $1), 0)`, env).Scan(&desired, &revision)
	return
}

// PlansSnapshotState is an environment's plans snapshot against its
// budget, as the API shows it.
type PlansSnapshotState struct {
	BudgetBytes  int64   `json:"budget_bytes"`
	StoredBytes  int64   `json:"stored_bytes"`
	MessageBytes int64   `json:"message_bytes"`
	FreeBytes    int64   `json:"free_bytes"`
	Utilization  float64 `json:"utilization"`
	// Level: ok under 80% of the budget, warning from 80%, full at the
	// budget (a write that would make it larger is refused).
	Level string `json:"level"`
	// Reason names the size closest to the budget: message or stored.
	Reason     string     `json:"reason"`
	MeasuredAt *time.Time `json:"measured_at"`
}

// State is c as the API shows it.
func (c SnapshotCapacity) State() PlansSnapshotState {
	st := PlansSnapshotState{BudgetBytes: c.BudgetBytes, StoredBytes: c.StoredBytes, MessageBytes: c.MessageBytes,
		FreeBytes: c.FreeBytes(), Utilization: math.Round(c.Utilization()*10000) / 10000, Level: c.Level(), Reason: c.Reason()}
	if !c.MeasuredAt.IsZero() {
		at := c.MeasuredAt
		st.MeasuredAt = &at
	}
	return st
}
