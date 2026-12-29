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

const subscriptionColumns = `id, consumer_username, api_definition_id, plan_id, origin,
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
	err := row.Scan(&s.ID, &s.ConsumerUsername, &s.ApiDefinitionID, &s.PlanID, &s.Origin,
		&s.Status, &s.RequestedBy, &s.ApprovedBy, &s.RequestedAt, &s.ApprovedAt,
		&s.RevokedAt, &s.Notes, &s.CreatedAt, &s.UpdatedAt)
	return &s, err
}

func scanSubscriptions(rows pgx.Rows) ([]model.Subscription, error) {
	var result []model.Subscription
	for rows.Next() {
		var s model.Subscription
		if err := rows.Scan(&s.ID, &s.ConsumerUsername, &s.ApiDefinitionID, &s.PlanID, &s.Origin,
			&s.Status, &s.RequestedBy, &s.ApprovedBy, &s.RequestedAt, &s.ApprovedAt,
			&s.RevokedAt, &s.Notes, &s.CreatedAt, &s.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scanning subscription: %w", err)
		}
		result = append(result, s)
	}
	return result, nil
}

var ErrPortalOwnerInactive = errors.New("the portal account is not active")

// Create inserts a new subscription: with s.ID when set (a portal one is
// named by its id), from the console unless s.Origin says otherwise.
func (r *SubscriptionRepository) Create(ctx context.Context, s *model.Subscription) error {
	id := s.ID
	if id == uuid.Nil {
		id = uuid.New()
	}
	origin := s.Origin
	if origin == "" {
		origin = model.SubscriptionFromConsole
	}
	err := r.pool.QueryRow(ctx,
		`INSERT INTO subscriptions (id, consumer_username, api_definition_id, plan_id, origin, status, requested_by, notes)
		 SELECT $1, $2, $3, $4, $5, $6, $7, $8
		 WHERE $5::text <> 'portal' OR EXISTS (
		     SELECT 1 FROM users WHERE id = $7 AND is_active FOR SHARE
		 )
		 RETURNING `+subscriptionColumns,
		id, s.ConsumerUsername, s.ApiDefinitionID, s.PlanID, origin, s.Status, s.RequestedBy, s.Notes,
	).Scan(&s.ID, &s.ConsumerUsername, &s.ApiDefinitionID, &s.PlanID, &s.Origin,
		&s.Status, &s.RequestedBy, &s.ApprovedBy, &s.RequestedAt, &s.ApprovedAt,
		&s.RevokedAt, &s.Notes, &s.CreatedAt, &s.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPortalOwnerInactive
	}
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
		 WHERE id = $2 AND status = 'pending'
		 AND (origin <> 'portal' OR EXISTS (
		     SELECT 1 FROM users u WHERE u.id = subscriptions.requested_by AND u.is_active FOR SHARE
		 ))`,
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
		`UPDATE subscriptions SET status = 'active', updated_at = NOW() WHERE id = $1 AND status = 'suspended'
		 AND (origin <> 'portal' OR EXISTS (
		     SELECT 1 FROM users u WHERE u.id = subscriptions.requested_by AND u.is_active FOR SHARE
		 ))`, id)
}

// DesiredPlan is the plan the consumer's group should be in env: that of
// its latest approved active console subscription whose API is deployed
// there (in the default environment while it is deployed nowhere); "" for
// none. A portal subscription's consumer is its own, written whole by the
// portal credentials: its group is never managed here.
func (r *SubscriptionRepository) DesiredPlan(ctx context.Context, consumer string, env uuid.UUID) (string, error) {
	var plan string
	err := r.pool.QueryRow(ctx,
		`SELECT s.plan_id FROM subscriptions s
		 WHERE s.consumer_username = $1 AND s.status = 'active' AND s.plan_id <> '' AND s.origin = 'console'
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

// PlanWanted tells whether an active console subscription of the consumer
// to plan gives it in env.
func (r *SubscriptionRepository) PlanWanted(ctx context.Context, consumer string, env uuid.UUID, plan string) (bool, error) {
	var wanted bool
	err := r.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM subscriptions s
		 WHERE s.consumer_username = $1 AND s.status = 'active' AND s.plan_id = $3 AND s.origin = 'console'
		   AND (EXISTS (SELECT 1 FROM api_deployments d
		                WHERE d.api_definition_id = s.api_definition_id AND d.environment_id = $2)
		        OR (NOT EXISTS (SELECT 1 FROM api_deployments d WHERE d.api_definition_id = s.api_definition_id)
		            AND EXISTS (SELECT 1 FROM environments e WHERE e.id = $2 AND e.is_default))))`,
		consumer, env, plan).Scan(&wanted)
	return wanted, err
}

// PlanGrant is the state of the consumer's group in an environment.
type PlanGrant struct {
	// Confirmed: the group a subscription set, confirmed written; "" none.
	Confirmed string
	// Intent, when HasIntent: a write whose outcome is unknown, and the
	// group it sets ("" removes it).
	Intent    string
	HasIntent bool
	// Version tells a change made since it was read.
	Version int64
}

// Grant is the consumer's group state in env, nil for none.
func (r *SubscriptionRepository) Grant(ctx context.Context, env uuid.UUID, consumer string) (*PlanGrant, error) {
	var (
		g                 PlanGrant
		confirmed, intent *string
	)
	err := r.pool.QueryRow(ctx,
		`SELECT confirmed_plan, intent_plan, version FROM consumer_plan_grants
		 WHERE environment_id = $1 AND consumer_username = $2`, env, consumer).Scan(&confirmed, &intent, &g.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if confirmed != nil {
		g.Confirmed = *confirmed
	}
	if intent != nil {
		g.Intent, g.HasIntent = *intent, true
	}
	return &g, nil
}

// SetIntent records a write about to be made, setting group ("" removes).
func (r *SubscriptionRepository) SetIntent(ctx context.Context, env uuid.UUID, consumer, group string) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO consumer_plan_grants (environment_id, consumer_username, intent_plan) VALUES ($1, $2, $3)
		 ON CONFLICT (environment_id, consumer_username)
		 DO UPDATE SET intent_plan = EXCLUDED.intent_plan, updated_at = NOW()`, env, consumer, group)
	return err
}

// ClearIntent records that no write is in doubt.
func (r *SubscriptionRepository) ClearIntent(ctx context.Context, env uuid.UUID, consumer string) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE consumer_plan_grants SET intent_plan = NULL, updated_at = NOW()
		 WHERE environment_id = $1 AND consumer_username = $2`, env, consumer)
	return err
}

// Confirm records the managed group as confirmed ("" none managed), no
// write in doubt.
func (r *SubscriptionRepository) Confirm(ctx context.Context, env uuid.UUID, consumer, group string) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO consumer_plan_grants (environment_id, consumer_username, confirmed_plan) VALUES ($1, $2, NULLIF($3, ''))
		 ON CONFLICT (environment_id, consumer_username)
		 DO UPDATE SET confirmed_plan = EXCLUDED.confirmed_plan, intent_plan = NULL, updated_at = NOW()`,
		env, consumer, group)
	return err
}

// MarkDirty records that the consumer's group in env is to reconcile.
func (r *SubscriptionRepository) MarkDirty(ctx context.Context, env uuid.UUID, consumer string) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO consumer_plan_grants AS g (environment_id, consumer_username, dirty, version) VALUES ($1, $2, TRUE, 1)
		 ON CONFLICT (environment_id, consumer_username)
		 DO UPDATE SET dirty = TRUE, version = g.version + 1, updated_at = NOW()`, env, consumer)
	return err
}

// Reconciled records the consumer's group in env reconciled as of version:
// still to reconcile if marked since. A row with nothing left to say goes.
func (r *SubscriptionRepository) Reconciled(ctx context.Context, env uuid.UUID, consumer string, version int64) error {
	if _, err := r.pool.Exec(ctx,
		`UPDATE consumer_plan_grants SET dirty = FALSE, updated_at = NOW()
		 WHERE environment_id = $1 AND consumer_username = $2 AND version = $3`, env, consumer, version); err != nil {
		return err
	}
	_, err := r.pool.Exec(ctx,
		`DELETE FROM consumer_plan_grants
		 WHERE environment_id = $1 AND consumer_username = $2
		   AND NOT dirty AND confirmed_plan IS NULL AND intent_plan IS NULL`, env, consumer)
	return err
}

// GrantEnvironments are the environments where the consumer's group has a
// state: managed, in doubt, or to reconcile.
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
		 JOIN subscriptions s ON s.consumer_username = g.consumer_username AND s.plan_id = g.confirmed_plan
		 WHERE s.id = $1 ORDER BY g.environment_id`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// HasUnsettled tells whether the consumer's group has anything left to
// settle somewhere: to reconcile, or a write in doubt.
func (r *SubscriptionRepository) HasUnsettled(ctx context.Context, consumer string) (bool, error) {
	var due bool
	err := r.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM consumer_plan_grants
		 WHERE consumer_username = $1 AND (dirty OR intent_plan IS NOT NULL))`, consumer).Scan(&due)
	return due, err
}

// PendingGrant names a consumer's group still to settle.
type PendingGrant struct {
	Environment uuid.UUID
	Consumer    string
}

// PendingGrants are the consumers' groups still to settle: to reconcile,
// or with a write in doubt.
func (r *SubscriptionRepository) PendingGrants(ctx context.Context) ([]PendingGrant, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT environment_id, consumer_username FROM consumer_plan_grants
		 WHERE dirty OR intent_plan IS NOT NULL ORDER BY updated_at`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (PendingGrant, error) {
		var p PendingGrant
		return p, row.Scan(&p.Environment, &p.Consumer)
	})
}

// PendingGrantsForAPI are the pending groups of the consumers subscribed to
// api (a change of its deployments marked them).
func (r *SubscriptionRepository) PendingGrantsForAPI(ctx context.Context, api uuid.UUID) ([]PendingGrant, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT g.environment_id, g.consumer_username FROM consumer_plan_grants g
		 WHERE (g.dirty OR g.intent_plan IS NOT NULL)
		   AND g.consumer_username IN (SELECT consumer_username FROM subscriptions
		                               WHERE api_definition_id = $1 AND plan_id <> '')
		 ORDER BY g.updated_at`, api)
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
	return r.lock(ctx, "subscription-grants:"+consumer+":"+env.String())
}

// lock holds the advisory lock key names until unlock.
func (r *SubscriptionRepository) lock(ctx context.Context, key string) (unlock func(), err error) {
	locks, err := r.lockPool(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := locks.Acquire(ctx)
	if err != nil {
		return nil, err
	}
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
