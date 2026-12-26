// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/model"
)

const subscriptionColumns = `id, consumer_username, api_definition_id, plan_id,
	status, requested_by, approved_by, requested_at, approved_at,
	revoked_at, notes, created_at, updated_at`

type SubscriptionRepository struct {
	pool *pgxpool.Pool

	lockOnce sync.Once
	locks    *pgxpool.Pool
	lockErr  error
}

func NewSubscriptionRepository(pool *pgxpool.Pool) *SubscriptionRepository {
	return &SubscriptionRepository{pool: pool}
}

func scanSubscription(row pgx.Row) (*model.Subscription, error) {
	var s model.Subscription
	err := row.Scan(&s.ID, &s.ConsumerUsername, &s.ApiDefinitionID, &s.PlanID,
		&s.Status, &s.RequestedBy, &s.ApprovedBy, &s.RequestedAt, &s.ApprovedAt,
		&s.RevokedAt, &s.Notes, &s.CreatedAt, &s.UpdatedAt)
	return &s, err
}

func scanSubscriptions(rows pgx.Rows) ([]model.Subscription, error) {
	var result []model.Subscription
	for rows.Next() {
		var s model.Subscription
		if err := rows.Scan(&s.ID, &s.ConsumerUsername, &s.ApiDefinitionID, &s.PlanID,
			&s.Status, &s.RequestedBy, &s.ApprovedBy, &s.RequestedAt, &s.ApprovedAt,
			&s.RevokedAt, &s.Notes, &s.CreatedAt, &s.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scanning subscription: %w", err)
		}
		result = append(result, s)
	}
	return result, nil
}

// Create inserts a new subscription.
func (r *SubscriptionRepository) Create(ctx context.Context, s *model.Subscription) error {
	err := r.pool.QueryRow(ctx,
		`INSERT INTO subscriptions (consumer_username, api_definition_id, plan_id, status, requested_by, notes)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 RETURNING `+subscriptionColumns,
		s.ConsumerUsername, s.ApiDefinitionID, s.PlanID, s.Status, s.RequestedBy, s.Notes,
	).Scan(&s.ID, &s.ConsumerUsername, &s.ApiDefinitionID, &s.PlanID,
		&s.Status, &s.RequestedBy, &s.ApprovedBy, &s.RequestedAt, &s.ApprovedAt,
		&s.RevokedAt, &s.Notes, &s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		return fmt.Errorf("creating subscription: %w", err)
	}
	return nil
}

// GetByID returns a single subscription.
func (r *SubscriptionRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.Subscription, error) {
	s, err := scanSubscription(r.pool.QueryRow(ctx,
		`SELECT `+subscriptionColumns+` FROM subscriptions WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting subscription: %w", err)
	}
	return s, nil
}

// List returns subscriptions with optional filters.
func (r *SubscriptionRepository) List(ctx context.Context, consumerUsername string, apiDefID *uuid.UUID, status string) ([]model.Subscription, error) {
	query := `SELECT ` + subscriptionColumns + ` FROM subscriptions WHERE 1=1`
	args := []interface{}{}
	argIdx := 1

	if consumerUsername != "" {
		query += fmt.Sprintf(` AND consumer_username = $%d`, argIdx)
		args = append(args, consumerUsername)
		argIdx++
	}
	if apiDefID != nil {
		query += fmt.Sprintf(` AND api_definition_id = $%d`, argIdx)
		args = append(args, *apiDefID)
		argIdx++
	}
	if status != "" {
		query += fmt.Sprintf(` AND status = $%d`, argIdx)
		args = append(args, status)
		argIdx++
	}

	query += ` ORDER BY created_at DESC`

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing subscriptions: %w", err)
	}
	defer rows.Close()
	return scanSubscriptions(rows)
}

// ErrSubscriptionState: the subscription is not in the state a transition
// starts from (another one won meanwhile).
var ErrSubscriptionState = errors.New("the subscription's status changed meanwhile")

// transition runs a status UPDATE that names the states it starts from:
// ErrSubscriptionState when no row was in one of them.
func (r *SubscriptionRepository) transition(ctx context.Context, sql string, args ...any) error {
	tag, err := r.pool.Exec(ctx, sql, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrSubscriptionState
	}
	return nil
}

// SetApproved makes a pending subscription active, with approval info.
func (r *SubscriptionRepository) SetApproved(ctx context.Context, id uuid.UUID, approvedBy uuid.UUID) error {
	return r.transition(ctx,
		`UPDATE subscriptions SET status = 'active', approved_by = $1, approved_at = NOW(), updated_at = NOW()
		 WHERE id = $2 AND status = 'pending'`,
		approvedBy, id)
}

// SetRevoked revokes a subscription in one of the from states.
func (r *SubscriptionRepository) SetRevoked(ctx context.Context, id uuid.UUID, notes string, from ...string) error {
	return r.transition(ctx,
		`UPDATE subscriptions SET status = 'revoked', revoked_at = NOW(), notes = CASE WHEN $1 = '' THEN notes ELSE $1 END, updated_at = NOW()
		 WHERE id = $2 AND status = ANY($3)`,
		notes, id, from)
}

// SetSuspended suspends an active subscription.
func (r *SubscriptionRepository) SetSuspended(ctx context.Context, id uuid.UUID) error {
	return r.transition(ctx,
		`UPDATE subscriptions SET status = 'suspended', updated_at = NOW() WHERE id = $1 AND status = 'active'`, id)
}

// SetReactivated makes a suspended subscription active again.
func (r *SubscriptionRepository) SetReactivated(ctx context.Context, id uuid.UUID) error {
	return r.transition(ctx,
		`UPDATE subscriptions SET status = 'active', updated_at = NOW() WHERE id = $1 AND status = 'suspended'`, id)
}

// DesiredPlan is the plan the consumer's group should be in env: that of
// its latest approved active subscription whose API is deployed there (in
// the default environment while it is deployed nowhere); "" for none.
func (r *SubscriptionRepository) DesiredPlan(ctx context.Context, consumer string, env uuid.UUID) (string, error) {
	var plan string
	err := r.pool.QueryRow(ctx,
		`SELECT s.plan_id FROM subscriptions s
		 WHERE s.consumer_username = $1 AND s.status = 'active' AND s.plan_id <> ''
		   AND (EXISTS (SELECT 1 FROM api_deployments d
		                WHERE d.api_definition_id = s.api_definition_id AND d.environment_id = $2)
		        OR (NOT EXISTS (SELECT 1 FROM api_deployments d WHERE d.api_definition_id = s.api_definition_id)
		            AND EXISTS (SELECT 1 FROM environments e WHERE e.id = $2 AND e.is_default)))
		 ORDER BY s.approved_at DESC NULLS LAST, s.id
		 LIMIT 1`, consumer, env).Scan(&plan)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return plan, err
}

// PlanGrant is a consumer group a subscription manages: Plan is the group,
// Pending a write intended or failed.
type PlanGrant struct {
	Plan    string
	Pending bool
}

// Grant is the managed group of the consumer in env, nil for none.
func (r *SubscriptionRepository) Grant(ctx context.Context, env uuid.UUID, consumer string) (*PlanGrant, error) {
	var g PlanGrant
	err := r.pool.QueryRow(ctx,
		`SELECT plan_id, pending FROM consumer_plan_grants WHERE environment_id = $1 AND consumer_username = $2`,
		env, consumer).Scan(&g.Plan, &g.Pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &g, nil
}

// PutGrant records the consumer's managed group in env.
func (r *SubscriptionRepository) PutGrant(ctx context.Context, env uuid.UUID, consumer, plan string, pending bool) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO consumer_plan_grants (environment_id, consumer_username, plan_id, pending)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (environment_id, consumer_username)
		 DO UPDATE SET plan_id = EXCLUDED.plan_id, pending = EXCLUDED.pending, updated_at = NOW()`,
		env, consumer, plan, pending)
	return err
}

// MarkGrantPending records that the consumer's managed group in env is
// still to settle.
func (r *SubscriptionRepository) MarkGrantPending(ctx context.Context, env uuid.UUID, consumer string) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE consumer_plan_grants SET pending = TRUE, updated_at = NOW()
		 WHERE environment_id = $1 AND consumer_username = $2`, env, consumer)
	return err
}

// DeleteGrant records that the consumer's group in env is no longer
// managed.
func (r *SubscriptionRepository) DeleteGrant(ctx context.Context, env uuid.UUID, consumer string) error {
	_, err := r.pool.Exec(ctx,
		`DELETE FROM consumer_plan_grants WHERE environment_id = $1 AND consumer_username = $2`, env, consumer)
	return err
}

// GrantEnvironments are the environments where the consumer has a managed
// group.
func (r *SubscriptionRepository) GrantEnvironments(ctx context.Context, consumer string) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT environment_id FROM consumer_plan_grants WHERE consumer_username = $1 ORDER BY environment_id`, consumer)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// GrantedEnvironments are the environments where the subscription's
// consumer has its plan's group managed.
func (r *SubscriptionRepository) GrantedEnvironments(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT g.environment_id FROM consumer_plan_grants g
		 JOIN subscriptions s ON s.consumer_username = g.consumer_username AND s.plan_id = g.plan_id
		 WHERE s.id = $1 ORDER BY g.environment_id`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// PendingGrant names a consumer's managed group still to settle.
type PendingGrant struct {
	Environment uuid.UUID
	Consumer    string
}

// PendingGrants are the managed groups still to settle.
func (r *SubscriptionRepository) PendingGrants(ctx context.Context) ([]PendingGrant, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT environment_id, consumer_username FROM consumer_plan_grants WHERE pending ORDER BY updated_at`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (PendingGrant, error) {
		var p PendingGrant
		return p, row.Scan(&p.Environment, &p.Consumer)
	})
}

// lockPool holds the advisory locks: a waiter holds one of its few
// connections, never one of the pool the holders work with, so a burst of
// waiters cannot starve the holder of the connections it needs.
func (r *SubscriptionRepository) lockPool(ctx context.Context) (*pgxpool.Pool, error) {
	r.lockOnce.Do(func() {
		cfg := r.pool.Config()
		cfg.MaxConns = max(1, min(4, cfg.MaxConns/4))
		cfg.MinConns = 0
		r.locks, r.lockErr = pgxpool.NewWithConfig(context.WithoutCancel(ctx), cfg)
	})
	return r.locks, r.lockErr
}

// LockGrants holds, across replicas, the consumer's group in env: it is
// reconciled there by one caller at a time. unlock lets it go.
func (r *SubscriptionRepository) LockGrants(ctx context.Context, consumer string, env uuid.UUID) (unlock func(), err error) {
	locks, err := r.lockPool(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := locks.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	key := "subscription-grants:" + consumer + ":" + env.String()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, key); err != nil {
		// a wait cut short may still be queued: the connection goes with it
		_ = conn.Conn().Close(context.WithoutCancel(ctx))
		conn.Release()
		return nil, err
	}
	return func() {
		// let go even when ctx is done; a connection that cannot is dropped
		// with its lock
		if _, err := conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, key); err != nil {
			_ = conn.Conn().Close(context.WithoutCancel(ctx))
		}
		conn.Release()
	}, nil
}
