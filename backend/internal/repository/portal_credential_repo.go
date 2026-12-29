// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PortalCredential is a portal subscription's key, sealed, and whether its
// consumers are to reconcile.
type PortalCredential struct {
	SubscriptionID uuid.UUID
	Consumer       string
	// KeySealed: "" while no key was issued, and once revoked.
	KeySealed   string
	KeyIssuedAt *time.Time
	Dirty       bool
	// Version tells a change made since it was read.
	Version int64
}

// ErrPortalKeyRefused: the subscription is not an active portal one of
// the developer's (it changed meanwhile).
var ErrPortalKeyRefused = errors.New("not an active portal subscription of this developer")

// PortalCredential is the subscription's credential, nil when it has none.
func (r *SubscriptionRepository) PortalCredential(ctx context.Context, sub uuid.UUID) (*PortalCredential, error) {
	var c PortalCredential
	var sealed *string
	err := r.pool.QueryRow(ctx,
		`SELECT subscription_id, consumer_username, key_sealed, key_issued_at, dirty, version
		 FROM portal_credentials WHERE subscription_id = $1`, sub).
		Scan(&c.SubscriptionID, &c.Consumer, &sealed, &c.KeyIssuedAt, &c.Dirty, &c.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading portal credential: %w", err)
	}
	if sealed != nil {
		c.KeySealed = *sealed
	}
	return &c, nil
}

// SetPortalKey records the sealed key of the developer's active portal
// subscription, its consumers to reconcile, in one statement that checks
// the subscription is still that: ErrPortalKeyRefused otherwise.
func (r *SubscriptionRepository) SetPortalKey(ctx context.Context, sub, developer uuid.UUID, sealed string) (time.Time, error) {
	var issued time.Time
	err := r.pool.QueryRow(ctx,
		`WITH eligible AS (
		     SELECT s.id FROM subscriptions s JOIN users u ON u.id = s.requested_by
		     WHERE s.id = $1 AND u.id = $2 AND u.is_active
		       AND s.origin = 'portal' AND s.status = 'active'
		     FOR SHARE OF s
		 )
		 UPDATE portal_credentials c
		 SET key_sealed = $3, key_issued_at = NOW(), dirty = TRUE, version = c.version + 1, updated_at = NOW()
		 FROM eligible WHERE c.subscription_id = eligible.id
		 RETURNING c.key_issued_at`, sub, developer, sealed).Scan(&issued)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, ErrPortalKeyRefused
	}
	return issued, err
}

// PortalCredentialReconciled clears the mark, unless a change came since
// version was read.
func (r *SubscriptionRepository) PortalCredentialReconciled(ctx context.Context, sub uuid.UUID, version int64) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE portal_credentials SET dirty = FALSE, updated_at = NOW()
		 WHERE subscription_id = $1 AND version = $2`, sub, version)
	return err
}

// MarkPortalCredential leaves the consumers to reconcile, to the worker.
func (r *SubscriptionRepository) MarkPortalCredential(ctx context.Context, sub uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `SELECT mark_portal_credential($1)`, sub)
	return err
}

// DeferPortalCredential moves a failed attempt behind work that has not
// run yet, without marking an already settled credential dirty again.
func (r *SubscriptionRepository) DeferPortalCredential(ctx context.Context, sub uuid.UUID) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE portal_credentials SET updated_at = NOW()
		 WHERE subscription_id = $1 AND dirty`, sub)
	return err
}

// MarkAllPortalCredentials marks every credential, for its consumers to be
// written again from its subscription (after a restore replaced them).
func (r *SubscriptionRepository) MarkAllPortalCredentials(ctx context.Context) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE portal_credentials SET dirty = TRUE, version = version + 1, updated_at = NOW()`)
	return err
}

// DeletePortalCredential drops the credential of a subscription that is
// gone, once its consumers were taken away (and nothing changed since
// version was read).
func (r *SubscriptionRepository) DeletePortalCredential(ctx context.Context, sub uuid.UUID, version int64) error {
	_, err := r.pool.Exec(ctx,
		`DELETE FROM portal_credentials c WHERE c.subscription_id = $1 AND c.version = $2
		   AND NOT EXISTS (SELECT 1 FROM subscriptions s WHERE s.id = c.subscription_id)`, sub, version)
	return err
}

// DuePortalCredentials are the credentials whose consumers are to
// reconcile, the longest waiting first.
func (r *SubscriptionRepository) DuePortalCredentials(ctx context.Context) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT subscription_id FROM portal_credentials WHERE dirty ORDER BY updated_at LIMIT 500`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// RetiredPortalCredentials finds outstanding removals after a user change.
// A deleted user has already been detached by ON DELETE SET NULL.
func (r *SubscriptionRepository) RetiredPortalCredentials(ctx context.Context, owner uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT c.subscription_id FROM portal_credentials c
		 JOIN subscriptions s ON s.id = c.subscription_id
		 WHERE c.dirty AND s.origin = 'portal' AND s.status IN ('suspended', 'revoked')
		   AND (s.requested_by = $1 OR s.requested_by IS NULL)`, owner)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// DuePortalCredentialsForAPI are those of api's subscriptions.
func (r *SubscriptionRepository) DuePortalCredentialsForAPI(ctx context.Context, api uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT c.subscription_id FROM portal_credentials c
		 JOIN subscriptions s ON s.id = c.subscription_id
		 WHERE c.dirty AND s.api_definition_id = $1 ORDER BY c.updated_at`, api)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// LockPortalCredential holds, across replicas, the subscription's
// consumers: they are reconciled by one caller at a time.
func (r *SubscriptionRepository) LockPortalCredential(ctx context.Context, sub uuid.UUID) (unlock func(), err error) {
	return r.lock(ctx, "portal-credential:"+sub.String())
}

// PublishedServices are the environments api is published to, each with
// the service its routes belong to there.
func (r *SubscriptionRepository) PublishedServices(ctx context.Context, api uuid.UUID) (map[uuid.UUID]string, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT environment_id, service_id FROM api_deployments
		 WHERE api_definition_id = $1 AND COALESCE(service_id, '') <> ''`, api)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uuid.UUID]string{}
	for rows.Next() {
		var env uuid.UUID
		var service string
		if err := rows.Scan(&env, &service); err != nil {
			return nil, err
		}
		out[env] = service
	}
	return out, rows.Err()
}

// OfferedPlans are the plans api offers on the portal, in order.
func (r *SubscriptionRepository) OfferedPlans(ctx context.Context, api uuid.UUID) ([]string, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT plan_id FROM api_plans WHERE api_definition_id = $1 ORDER BY position, plan_id`, api)
	if err != nil {
		return nil, err
	}
	plans, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if plans == nil {
		plans = []string{}
	}
	return plans, err
}

// SetOfferedPlans replaces the plans api offers, in the order given.
func (r *SubscriptionRepository) SetOfferedPlans(ctx context.Context, api uuid.UUID, plans []string) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		return replaceOfferedPlans(ctx, tx, api, plans)
	})
}

func replaceOfferedPlans(ctx context.Context, tx pgx.Tx, api uuid.UUID, plans []string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM api_plans WHERE api_definition_id = $1`, api); err != nil {
		return err
	}
	for i, plan := range plans {
		if _, err := tx.Exec(ctx,
			`INSERT INTO api_plans (api_definition_id, plan_id, position) VALUES ($1, $2, $3)`,
			api, plan, i); err != nil {
			return err
		}
	}
	return nil
}
