// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"fmt"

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

// Status is the subscription's status now.
func (r *SubscriptionRepository) Status(ctx context.Context, id uuid.UUID) (string, error) {
	var status string
	err := r.pool.QueryRow(ctx, `SELECT status FROM subscriptions WHERE id = $1`, id).Scan(&status)
	return status, err
}

// GrantedEnvironments are the environments of the subscription's grants.
func (r *SubscriptionRepository) GrantedEnvironments(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT environment_id FROM subscription_grants WHERE subscription_id = $1 ORDER BY granted_at, environment_id`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// GrantIfActive records the subscription's grant in env while it is
// active: false, and nothing recorded, when it is not. The subscription's
// row is held meanwhile, so a transition out of active waits for the grant
// and then finds it.
func (r *SubscriptionRepository) GrantIfActive(ctx context.Context, id, env uuid.UUID) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM subscriptions WHERE id = $1 FOR SHARE`, id).Scan(&status); err != nil {
		return false, err
	}
	if status != "active" {
		return false, nil
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO subscription_grants (subscription_id, environment_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		id, env); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// Ungrant removes the subscription's grant in env.
func (r *SubscriptionRepository) Ungrant(ctx context.Context, id, env uuid.UUID) error {
	_, err := r.pool.Exec(ctx,
		`DELETE FROM subscription_grants WHERE subscription_id = $1 AND environment_id = $2`, id, env)
	return err
}

// OtherActiveGrants counts the grants in env of the consumer's other
// active subscriptions to the plan.
func (r *SubscriptionRepository) OtherActiveGrants(ctx context.Context, consumer, plan string, env, exclude uuid.UUID) (int, error) {
	var n int
	err := r.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM subscription_grants g JOIN subscriptions s ON s.id = g.subscription_id
		 WHERE s.consumer_username = $1 AND s.plan_id = $2 AND g.environment_id = $3
		   AND s.status = 'active' AND s.id <> $4`,
		consumer, plan, env, exclude).Scan(&n)
	return n, err
}

// PendingRelease is a grant of a subscription no longer active.
type PendingRelease struct {
	Subscription model.Subscription
	Environment  uuid.UUID
}

// PendingReleases are the grants of subscriptions no longer active: plans
// still to take away.
func (r *SubscriptionRepository) PendingReleases(ctx context.Context) ([]PendingRelease, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT g.environment_id, s.id FROM subscription_grants g JOIN subscriptions s ON s.id = g.subscription_id
		 WHERE s.status <> 'active' ORDER BY g.granted_at`)
	if err != nil {
		return nil, err
	}
	type pair struct {
		env, sub uuid.UUID
	}
	pairs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (pair, error) {
		var p pair
		return p, row.Scan(&p.env, &p.sub)
	})
	if err != nil {
		return nil, err
	}
	var out []PendingRelease
	for _, p := range pairs {
		sub, err := r.GetByID(ctx, p.sub)
		if err != nil {
			return nil, err
		}
		if sub != nil {
			out = append(out, PendingRelease{Subscription: *sub, Environment: p.env})
		}
	}
	return out, nil
}

// LockGrants holds, across replicas, the grants of the consumer in env:
// a plan is given and taken away there one subscription at a time. unlock
// lets them go.
func (r *SubscriptionRepository) LockGrants(ctx context.Context, consumer string, env uuid.UUID) (unlock func(), err error) {
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	key := "subscription-grants:" + consumer + ":" + env.String()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, key); err != nil {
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
