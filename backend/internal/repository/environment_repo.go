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

// EnvironmentQuerier defines the read interface used by the gateway client registry.
type EnvironmentQuerier interface {
	GetByID(ctx context.Context, id uuid.UUID) (*model.Environment, error)
	GetDefault(ctx context.Context) (*model.Environment, error)
	List(ctx context.Context) ([]model.Environment, error)
}

type EnvironmentRepository struct {
	pool *pgxpool.Pool
}

func NewEnvironmentRepository(pool *pgxpool.Pool) *EnvironmentRepository {
	return &EnvironmentRepository{pool: pool}
}

func (r *EnvironmentRepository) List(ctx context.Context) ([]model.Environment, error) {
	query := `SELECT id, name, slug, description, color, sort_order, is_default,
		metrics_url, engine, created_by, created_at, updated_at
		FROM environments ORDER BY sort_order, name`

	rows, err := r.pool.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var envs []model.Environment
	for rows.Next() {
		var e model.Environment
		if err := rows.Scan(
			&e.ID, &e.Name, &e.Slug, &e.Description, &e.Color, &e.SortOrder, &e.IsDefault,
			&e.MetricsURL, &e.Engine, &e.CreatedBy, &e.CreatedAt, &e.UpdatedAt,
		); err != nil {
			return nil, err
		}
		envs = append(envs, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return envs, nil
}

func (r *EnvironmentRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.Environment, error) {
	query := `SELECT id, name, slug, description, color, sort_order, is_default,
		metrics_url, engine, created_by, created_at, updated_at
		FROM environments WHERE id = $1`

	var e model.Environment
	err := r.pool.QueryRow(ctx, query, id).Scan(
		&e.ID, &e.Name, &e.Slug, &e.Description, &e.Color, &e.SortOrder, &e.IsDefault,
		&e.MetricsURL, &e.Engine, &e.CreatedBy, &e.CreatedAt, &e.UpdatedAt,
	)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &e, nil
}

func (r *EnvironmentRepository) GetDefault(ctx context.Context) (*model.Environment, error) {
	query := `SELECT id, name, slug, description, color, sort_order, is_default,
		metrics_url, engine, created_by, created_at, updated_at
		FROM environments WHERE is_default = TRUE LIMIT 1`

	var e model.Environment
	err := r.pool.QueryRow(ctx, query).Scan(
		&e.ID, &e.Name, &e.Slug, &e.Description, &e.Color, &e.SortOrder, &e.IsDefault,
		&e.MetricsURL, &e.Engine, &e.CreatedBy, &e.CreatedAt, &e.UpdatedAt,
	)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &e, nil
}

func (r *EnvironmentRepository) GetBySlug(ctx context.Context, slug string) (*model.Environment, error) {
	query := `SELECT id, name, slug, description, color, sort_order, is_default,
		metrics_url, engine, created_by, created_at, updated_at
		FROM environments WHERE slug = $1`

	var e model.Environment
	err := r.pool.QueryRow(ctx, query, slug).Scan(
		&e.ID, &e.Name, &e.Slug, &e.Description, &e.Color, &e.SortOrder, &e.IsDefault,
		&e.MetricsURL, &e.Engine, &e.CreatedBy, &e.CreatedAt, &e.UpdatedAt,
	)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &e, nil
}

func (r *EnvironmentRepository) Create(ctx context.Context, env *model.Environment) error {
	query := `INSERT INTO environments (name, slug, description, color, sort_order, is_default,
		metrics_url, created_by, engine)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, COALESCE(NULLIF($9, ''), 'fuseone-gw'))
		RETURNING id, engine, created_at, updated_at`

	return r.pool.QueryRow(ctx, query,
		env.Name, env.Slug, env.Description, env.Color, env.SortOrder, env.IsDefault,
		env.MetricsURL, env.CreatedBy, env.Engine,
	).Scan(&env.ID, &env.Engine, &env.CreatedAt, &env.UpdatedAt)
}

func (r *EnvironmentRepository) Update(ctx context.Context, env *model.Environment) error {
	query := `UPDATE environments SET name=$1, slug=$2, description=$3, color=$4, sort_order=$5,
		metrics_url=$6, engine=COALESCE(NULLIF($8, ''), engine), updated_at=NOW()
		WHERE id=$7`

	_, err := r.pool.Exec(ctx, query,
		env.Name, env.Slug, env.Description, env.Color, env.SortOrder,
		env.MetricsURL, env.ID, env.Engine,
	)
	return err
}

// ErrEnvironmentNotFound also covers an environment removed between
// client lookup and publication.
var ErrEnvironmentNotFound = errors.New("environment not found")

func (r *EnvironmentRepository) Delete(ctx context.Context, id uuid.UUID) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// Lock the environment first, as publications do, and check the
	// default flag after any concurrent switch has finished.
	var isDefault bool
	err = tx.QueryRow(ctx, `SELECT is_default FROM environments WHERE id = $1 FOR UPDATE`, id).Scan(&isDefault)
	if err != nil {
		return err
	}
	if isDefault {
		return fmt.Errorf("cannot delete the default environment")
	}

	// Cascade order depends on deployment history. Two environments can
	// share several Event APIs, so take the status trigger's locks in a
	// consistent order before starting either cascade.
	if _, err := tx.Exec(ctx, `SELECT a.id FROM event_apis a
		JOIN event_api_deployments d ON d.event_api_id = a.id
		WHERE d.environment_id = $1 ORDER BY a.id FOR NO KEY UPDATE OF a`, id); err != nil {
		return err
	}
	// The plans the environment serves are read with where they are
	// served: they get a new version, taken as every writer of a plan's
	// access takes it, rows first and in one order, before the cascade
	// advances any access generation. A closed plan is served nowhere.
	if _, err := tx.Exec(ctx, `UPDATE plans SET version = version + 1 WHERE id IN (
		SELECT pl.id FROM plans pl
		WHERE pl.status <> 'closed' AND EXISTS (SELECT 1 FROM api_deployment_plans dp
			JOIN api_deployments d ON d.id = dp.api_deployment_id
			WHERE dp.plan_id = pl.id AND d.api_definition_id = pl.api_definition_id
				AND d.environment_id = $1 AND d.auth_mode = 'plans')
		ORDER BY pl.id FOR NO KEY UPDATE)`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM environments WHERE id = $1`, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (r *EnvironmentRepository) SetDefault(ctx context.Context, id uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Unset current default
	if _, err := tx.Exec(ctx, `UPDATE environments SET is_default = FALSE WHERE is_default = TRUE`); err != nil {
		return err
	}

	// Set new default
	tag, err := tx.Exec(ctx, `UPDATE environments SET is_default = TRUE WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("environment not found")
	}

	return tx.Commit(ctx)
}
