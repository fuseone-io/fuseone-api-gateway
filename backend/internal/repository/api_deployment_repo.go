// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/model"
)

const apiDeployColumns = `id, api_definition_id, environment_id, service_id,
	route_ids, sync_status, deployed_at, deployed_by,
	definition_snapshot, promotion_request_id, created_at, updated_at`

type ApiDeploymentRepository struct {
	pool  *pgxpool.Pool
	guard ChangeGuard
}

// SetPublicationGuard has every publication that changes the environment
// checked by g, in its transaction, before it commits.
func (r *ApiDeploymentRepository) SetPublicationGuard(g ChangeGuard) { r.guard = g }

// Querier reads what is committed.
func (r *ApiDeploymentRepository) Querier() AdhesionQuerier { return r.pool }

func NewApiDeploymentRepository(pool *pgxpool.Pool) *ApiDeploymentRepository {
	return &ApiDeploymentRepository{pool: pool}
}

func scanApiDeployment(row pgx.Row) (*model.ApiDeployment, error) {
	var d model.ApiDeployment
	err := row.Scan(&d.ID, &d.ApiDefinitionID, &d.EnvironmentID, &d.ServiceID,
		&d.RouteIDs, &d.SyncStatus, &d.DeployedAt, &d.DeployedBy,
		&d.DefinitionSnapshot, &d.PromotionRequestID, &d.CreatedAt, &d.UpdatedAt)
	return &d, err
}

func scanApiDeployments(rows pgx.Rows) ([]model.ApiDeployment, error) {
	var deployments []model.ApiDeployment
	for rows.Next() {
		var d model.ApiDeployment
		if err := rows.Scan(&d.ID, &d.ApiDefinitionID, &d.EnvironmentID, &d.ServiceID,
			&d.RouteIDs, &d.SyncStatus, &d.DeployedAt, &d.DeployedBy,
			&d.DefinitionSnapshot, &d.PromotionRequestID, &d.CreatedAt, &d.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scanning api deployment: %w", err)
		}
		deployments = append(deployments, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return deployments, nil
}

// A publication spans a single call to the deployer. The store client
// carries its context through the in-process request to Write and Get.
// No shared client or repository is rebound to a transaction.
type publicationKey struct{}

type publication struct {
	tx      pgx.Tx
	pool    *pgxpool.Pool
	env     uuid.UUID
	next    int64
	changed bool
}

func currentPublication(ctx context.Context, pool *pgxpool.Pool, env uuid.UUID) *publication {
	p, _ := ctx.Value(publicationKey{}).(*publication)
	if p != nil && p.pool == pool && p.env == env {
		return p
	}
	return nil
}

func deploymentQuery(ctx context.Context, pool *pgxpool.Pool, env uuid.UUID) rowQuerier {
	if p := currentPublication(ctx, pool, env); p != nil {
		return p.tx
	}
	return pool
}

// Publish serializes deployments in this environment. The previous IDs,
// resource changes, cleanup and deployment record share one transaction.
// Callers must finish all work synchronously and run callbacks afterwards.
func (r *ApiDeploymentRepository) Publish(ctx context.Context, env uuid.UUID, fn func(context.Context) error) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// The one writer of route plan bindings (000072), for this transaction.
	if _, err := tx.Exec(ctx, `SELECT set_config('fuseone.plan_binding_writer', 'publication', true)`); err != nil {
		return err
	}
	_, err = changeAndCommit(ctx, tx, env, func(tx pgx.Tx, next int64) (bool, error) {
		p := &publication{tx: tx, pool: r.pool, env: env, next: next}
		if err := fn(context.WithValue(ctx, publicationKey{}, p)); err != nil {
			return false, err
		}
		// A no-op on the gateway can still have recorded the deployment.
		if !p.changed {
			return false, tx.Commit(ctx)
		}
		if r.guard != nil {
			if err := r.guard(ctx, tx, env); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	return err
}

// PublicationTx is the transaction of the publication in env that ctx
// runs in, from Publish; nil outside one. Writes made in it commit with the
// publication.
func (r *ApiDeploymentRepository) PublicationTx(ctx context.Context, env uuid.UUID) pgx.Tx {
	if p := currentPublication(ctx, r.pool, env); p != nil {
		return p.tx
	}
	return nil
}

// SetPromotion records, in tx, the publication's, that the API's deployment
// in env is of promotion (nil: of no promotion).
func (r *ApiDeploymentRepository) SetPromotion(ctx context.Context, tx pgx.Tx, api, env uuid.UUID, promotion *uuid.UUID) error {
	tag, err := tx.Exec(ctx, `UPDATE api_deployments SET promotion_request_id = $3
		WHERE api_definition_id = $1 AND environment_id = $2`, api, env, promotion)
	if err != nil {
		return fmt.Errorf("recording the deployment's promotion: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("recording the deployment's promotion: no deployment")
	}
	return nil
}

// Upsert creates or updates a deployment record for an API in an environment.
func (r *ApiDeploymentRepository) Upsert(ctx context.Context, apiDefID, envID uuid.UUID, serviceID string, routeIDs []string, snapshot json.RawMessage, deployedBy *uuid.UUID) (*model.ApiDeployment, error) {
	return r.UpsertInMode(ctx, apiDefID, envID, serviceID, routeIDs, snapshot, deployedBy, model.AuthModeLegacy)
}

// UpsertInMode is Upsert of a deployment created in mode. An existing
// deployment keeps its mode: SetPlansMode switches it.
func (r *ApiDeploymentRepository) UpsertInMode(ctx context.Context, apiDefID, envID uuid.UUID, serviceID string, routeIDs []string, snapshot json.RawMessage, deployedBy *uuid.UUID, mode string) (*model.ApiDeployment, error) {
	routeIDsJSON, _ := json.Marshal(routeIDs)

	d, err := scanApiDeployment(deploymentQuery(ctx, r.pool, envID).QueryRow(ctx,
		`INSERT INTO api_deployments (api_definition_id, environment_id, service_id, route_ids, sync_status, deployed_at, deployed_by, definition_snapshot, auth_mode)
		 VALUES ($1, $2, $3, $4, 'synced', NOW(), $5, $6, $7)
		 ON CONFLICT (api_definition_id, environment_id) DO UPDATE SET
			service_id = EXCLUDED.service_id,
			route_ids = EXCLUDED.route_ids,
			sync_status = EXCLUDED.sync_status,
			deployed_at = EXCLUDED.deployed_at,
			deployed_by = EXCLUDED.deployed_by,
			definition_snapshot = EXCLUDED.definition_snapshot,
			promotion_request_id = NULL, -- also the trigger's, from 000055
			updated_at = NOW()
		 RETURNING `+apiDeployColumns,
		apiDefID, envID, serviceID, routeIDsJSON, deployedBy, snapshot, mode))
	if err != nil {
		return nil, fmt.Errorf("upserting api deployment: %w", err)
	}
	return d, nil
}

// GetByAPIAndEnv returns the deployment for a specific API in a specific environment.
func (r *ApiDeploymentRepository) GetByAPIAndEnv(ctx context.Context, apiDefID, envID uuid.UUID) (*model.ApiDeployment, error) {
	d, err := scanApiDeployment(deploymentQuery(ctx, r.pool, envID).QueryRow(ctx,
		`SELECT `+apiDeployColumns+` FROM api_deployments
		 WHERE api_definition_id = $1 AND environment_id = $2`, apiDefID, envID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting api deployment: %w", err)
	}
	return d, nil
}

// ListByAPI returns all deployments for a given API (one per environment).
func (r *ApiDeploymentRepository) ListByAPI(ctx context.Context, apiDefID uuid.UUID) ([]model.ApiDeployment, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT `+apiDeployColumns+` FROM api_deployments
		 WHERE api_definition_id = $1 ORDER BY deployed_at DESC`, apiDefID)
	if err != nil {
		return nil, fmt.Errorf("listing api deployments: %w", err)
	}
	defer rows.Close()
	return scanApiDeployments(rows)
}

// RemovePublication commits removal of the resources and their deployment
// record together. Environments completed before a later failure are safe
// to skip when the caller retries.
func (r *ApiDeploymentRepository) RemovePublication(ctx context.Context, api, env uuid.UUID, remove func(context.Context, model.ApiDeployment) error) error {
	return r.Publish(ctx, env, func(ctx context.Context) error {
		current, err := r.GetByAPIAndEnv(ctx, api, env)
		if err != nil || current == nil {
			return err
		}
		if err := remove(ctx, *current); err != nil {
			return err
		}
		p := currentPublication(ctx, r.pool, env)
		_, err = p.tx.Exec(ctx, `DELETE FROM api_deployments WHERE id = $1`, current.ID)
		return err
	})
}

// DeleteByAPIAndEnv removes a deployment record.
func (r *ApiDeploymentRepository) DeleteByAPIAndEnv(ctx context.Context, apiDefID, envID uuid.UUID) error {
	_, err := r.pool.Exec(ctx,
		`DELETE FROM api_deployments WHERE api_definition_id = $1 AND environment_id = $2`,
		apiDefID, envID)
	return err
}

// DeleteByAPI removes all deployment records for an API.
func (r *ApiDeploymentRepository) DeleteByAPI(ctx context.Context, apiDefID uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM api_deployments WHERE api_definition_id = $1`, apiDefID)
	return err
}
