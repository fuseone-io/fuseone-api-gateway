// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/model"
)

const apiDefColumns = `id, name, description, definition, sync_status, service_id,
		route_ids, created_by, created_at, updated_at, deployed_at,
		version, api_group_id, cloned_from_id, lifecycle_status, sunset_date, slug`

type ApiDefinitionRepository struct {
	pool        *pgxpool.Pool
	deleteSlots chan struct{}
}

func NewApiDefinitionRepository(pool *pgxpool.Pool) *ApiDefinitionRepository {
	return &ApiDefinitionRepository{pool: pool, deleteSlots: make(chan struct{}, 4)}
}

func scanApiDef(row pgx.Row) (*model.ApiDefinition, error) {
	var d model.ApiDefinition
	err := row.Scan(&d.ID, &d.Name, &d.Description, &d.Definition, &d.SyncStatus,
		&d.ServiceID, &d.RouteIDs, &d.CreatedBy, &d.CreatedAt,
		&d.UpdatedAt, &d.DeployedAt,
		&d.Version, &d.ApiGroupID, &d.ClonedFromID, &d.LifecycleStatus, &d.SunsetDate, &d.Slug)
	return &d, err
}

func scanApiDefs(rows pgx.Rows) ([]model.ApiDefinition, error) {
	var defs []model.ApiDefinition
	for rows.Next() {
		var d model.ApiDefinition
		if err := rows.Scan(&d.ID, &d.Name, &d.Description, &d.Definition, &d.SyncStatus,
			&d.ServiceID, &d.RouteIDs, &d.CreatedBy, &d.CreatedAt,
			&d.UpdatedAt, &d.DeployedAt,
			&d.Version, &d.ApiGroupID, &d.ClonedFromID, &d.LifecycleStatus, &d.SunsetDate, &d.Slug); err != nil {
			return nil, fmt.Errorf("scanning api definition: %w", err)
		}
		defs = append(defs, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return defs, nil
}

func (r *ApiDefinitionRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.ApiDefinition, error) {
	d, err := scanApiDef(r.pool.QueryRow(ctx,
		`SELECT `+apiDefColumns+` FROM api_definitions WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting api definition: %w", err)
	}
	return d, nil
}

func (r *ApiDefinitionRepository) List(ctx context.Context, page, pageSize int, search, syncStatus, lifecycleStatus, apiGroupID string) ([]model.ApiDefinition, int, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	offset := (page - 1) * pageSize

	// Build WHERE clause
	where := "WHERE 1=1"
	args := []any{}
	argIdx := 1

	if search != "" {
		where += fmt.Sprintf(" AND (name ILIKE $%d OR description ILIKE $%d)", argIdx, argIdx)
		args = append(args, "%"+search+"%")
		argIdx++
	}
	if syncStatus != "" {
		where += fmt.Sprintf(" AND sync_status = $%d", argIdx)
		args = append(args, syncStatus)
		argIdx++
	}
	if lifecycleStatus != "" {
		where += fmt.Sprintf(" AND lifecycle_status = $%d", argIdx)
		args = append(args, lifecycleStatus)
		argIdx++
	}
	if apiGroupID != "" {
		where += fmt.Sprintf(" AND api_group_id = $%d", argIdx)
		args = append(args, apiGroupID)
		argIdx++
	}

	// Count
	var total int
	err := r.pool.QueryRow(ctx, "SELECT COUNT(*) FROM api_definitions "+where, args...).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("counting api definitions: %w", err)
	}

	// Fetch
	query := fmt.Sprintf(
		`SELECT `+apiDefColumns+`
		 FROM api_definitions %s ORDER BY created_at DESC LIMIT $%d OFFSET $%d`,
		where, argIdx, argIdx+1)
	args = append(args, pageSize, offset)

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("listing api definitions: %w", err)
	}
	defer rows.Close()

	defs, err := scanApiDefs(rows)
	if err != nil {
		return nil, 0, err
	}

	return defs, total, nil
}

func (r *ApiDefinitionRepository) Create(ctx context.Context, d *model.ApiDefinition) error {
	return r.pool.QueryRow(ctx,
		`INSERT INTO api_definitions (name, description, definition, sync_status, created_by,
		 version, api_group_id, cloned_from_id, lifecycle_status)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 RETURNING id, created_at, updated_at, api_group_id`,
		d.Name, d.Description, d.Definition, d.SyncStatus, d.CreatedBy,
		d.Version, d.ApiGroupID, d.ClonedFromID, d.LifecycleStatus,
	).Scan(&d.ID, &d.CreatedAt, &d.UpdatedAt, &d.ApiGroupID)
}

// replaceDefinition replaces a definition's name, description and
// definition, and returns it, only if one of them changes: no row means
// none did. A deployed definition that changes is out of sync with its
// deployments; any other is a draft.
const replaceDefinition = `UPDATE api_definitions
	SET name = $2, description = $3, definition = $4, updated_at = clock_timestamp(),
	    sync_status = CASE WHEN sync_status IN ('synced', 'out_of_sync') THEN 'out_of_sync' ELSE 'draft' END
	WHERE id = $1 AND (name, description, definition) IS DISTINCT FROM ($2, $3, $4::jsonb)
	RETURNING ` + apiDefColumns

func (r *ApiDefinitionRepository) Update(ctx context.Context, id uuid.UUID, name, description string, definition json.RawMessage, syncStatus string) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE api_definitions
		 SET name = $2, description = $3, definition = $4, sync_status = $5, updated_at = NOW()
		 WHERE id = $1`,
		id, name, description, definition, syncStatus)
	if err != nil {
		return fmt.Errorf("updating api definition: %w", err)
	}
	return nil
}

// Replace replaces the definition with id, and tells whether anything
// changed: a write of what is stored leaves it, its status and its
// updated_at as they are.
func (r *ApiDefinitionRepository) Replace(ctx context.Context, id uuid.UUID, name, description string, definition json.RawMessage) (*model.ApiDefinition, bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	stored, err := scanApiDef(tx.QueryRow(ctx, `SELECT `+apiDefColumns+` FROM api_definitions WHERE id=$1 FOR UPDATE`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("reading api definition: %w", err)
	}
	d, result, err := replaceLocked(ctx, tx, stored, name, description, definition)
	return d, result == UpsertUpdated, err
}

// GetBySlug is the definition the slug names, or nil.
func (r *ApiDefinitionRepository) GetBySlug(ctx context.Context, slug string) (*model.ApiDefinition, error) {
	d, err := scanApiDef(r.pool.QueryRow(ctx,
		`SELECT `+apiDefColumns+` FROM api_definitions WHERE slug = $1`, slug))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading api definition by slug: %w", err)
	}
	return d, nil
}

// Upserted is what UpsertBySlug did.
type Upserted int

const (
	UpsertUnchanged Upserted = iota
	UpsertCreated
	UpsertUpdated
)

// errSlugVanished is a definition deleted between the insert that found it
// and the lock: the upsert starts again.
var errSlugVanished = errors.New("the definition was deleted while being written")

// UpsertBySlug creates the draft the slug names, or replaces the name,
// description and definition of the one it names, with what keep makes of
// the stored definition and the one sent. Nothing is written when they are
// what is stored. Clients racing on one slug make one definition: the
// unique index sends all but the first to the replacement, which the row
// lock orders.
func (r *ApiDefinitionRepository) UpsertBySlug(ctx context.Context, slug, name, description string, definition json.RawMessage,
	createdBy *uuid.UUID, keep func(stored, sent json.RawMessage) (json.RawMessage, error)) (*model.ApiDefinition, Upserted, error) {
	for range 3 {
		d, result, err := r.upsertBySlug(ctx, slug, name, description, definition, createdBy, keep)
		if !errors.Is(err, errSlugVanished) {
			return d, result, err
		}
	}
	return nil, UpsertUnchanged, fmt.Errorf("upserting api definition %s: %w", slug, errSlugVanished)
}

func (r *ApiDefinitionRepository) upsertBySlug(ctx context.Context, slug, name, description string, definition json.RawMessage,
	createdBy *uuid.UUID, keep func(stored, sent json.RawMessage) (json.RawMessage, error)) (*model.ApiDefinition, Upserted, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, UpsertUnchanged, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	created, err := scanApiDef(tx.QueryRow(ctx, `INSERT INTO api_definitions
			(slug, name, description, definition, sync_status, created_by, version, lifecycle_status)
		VALUES ($1, $2, $3, $4, 'draft', $5, 'v1', $6)
		ON CONFLICT (slug) WHERE slug IS NOT NULL DO NOTHING
		RETURNING `+apiDefColumns, slug, name, description, definition, createdBy, model.LifecycleDraft))
	switch {
	case err == nil:
		return created, UpsertCreated, tx.Commit(ctx)
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, UpsertUnchanged, fmt.Errorf("creating api definition %s: %w", slug, err)
	}
	stored, err := scanApiDef(tx.QueryRow(ctx,
		`SELECT `+apiDefColumns+` FROM api_definitions WHERE slug = $1 FOR UPDATE`, slug))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, UpsertUnchanged, errSlugVanished
	case err != nil:
		return nil, UpsertUnchanged, fmt.Errorf("reading api definition %s: %w", slug, err)
	}
	merged, err := keep(stored.Definition, definition)
	if err != nil {
		return nil, UpsertUnchanged, err
	}
	return replaceLocked(ctx, tx, stored, name, description, merged)
}

// Return the row from this write, including a no-op. Reading it again
// after commit could return a later edit or lose the result to a delete.
func replaceLocked(ctx context.Context, tx pgx.Tx, stored *model.ApiDefinition, name, description string, definition json.RawMessage) (*model.ApiDefinition, Upserted, error) {
	updated, err := scanApiDef(tx.QueryRow(ctx, replaceDefinition, stored.ID, name, description, definition))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return stored, UpsertUnchanged, tx.Commit(ctx)
	case err != nil:
		return nil, UpsertUnchanged, fmt.Errorf("replacing api definition %s: %w", stored.ID, err)
	}
	return updated, UpsertUpdated, tx.Commit(ctx)
}

// SavePublishedIDs updates the editable copy only when its timestamp
// and its JSONB definition still match what went to the gateway. An edit
// during deployment, or an older approved snapshot, leaves it untouched.
func (r *ApiDefinitionRepository) SavePublishedIDs(ctx context.Context, env, id uuid.UUID, readAt time.Time, published, withIDs json.RawMessage, serviceID string, routeIDs []string) error {
	ids, err := json.Marshal(routeIDs)
	if err != nil {
		return err
	}
	var updated uuid.UUID
	err = deploymentQuery(ctx, r.pool, env).QueryRow(ctx, `UPDATE api_definitions
            SET definition = $4, service_id = $5, route_ids = $6,
                sync_status = 'synced', deployed_at = NOW(), updated_at = clock_timestamp(),
                lifecycle_status = CASE WHEN lifecycle_status = 'draft' THEN 'active' ELSE lifecycle_status END
            WHERE id = $1 AND updated_at = $2 AND definition = $3::jsonb
            RETURNING id`, id, readAt, published, withIDs, serviceID, ids).Scan(&updated)
	if err == pgx.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("saving published definition: %w", err)
	}
	return nil
}

// DeleteIfUndeployed closes the gap between the last environment cleanup
// and the cascade. FOR UPDATE serializes this check with a new deployment's
// foreign key check. Read the remaining deployments in a separate statement
// so that a publish finishing while we waited is visible at READ COMMITTED.
func (r *ApiDefinitionRepository) DeleteIfUndeployed(ctx context.Context, id uuid.UUID) (bool, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var locked uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id FROM api_definitions WHERE id = $1 FOR UPDATE`, id).Scan(&locked)
	if err == pgx.ErrNoRows {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM api_definitions WHERE id = $1
        AND NOT EXISTS (SELECT 1 FROM api_deployments WHERE api_definition_id = $1)`, id)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	return true, tx.Commit(ctx)
}

func (r *ApiDefinitionRepository) Delete(ctx context.Context, id uuid.UUID) error {
	_, err := r.pool.Exec(ctx, "DELETE FROM api_definitions WHERE id = $1", id)
	return err
}

func (r *ApiDefinitionRepository) UpdateLifecycleStatus(ctx context.Context, id uuid.UUID, status string, sunsetDate *time.Time) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE api_definitions
		 SET lifecycle_status = $2, sunset_date = $3, updated_at = NOW()
		 WHERE id = $1`,
		id, status, sunsetDate)
	if err != nil {
		return fmt.Errorf("updating lifecycle status: %w", err)
	}
	return nil
}

func (r *ApiDefinitionRepository) ListByGroup(ctx context.Context, apiGroupID uuid.UUID) ([]model.ApiDefinition, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT `+apiDefColumns+`
		 FROM api_definitions WHERE api_group_id = $1
		 ORDER BY created_at DESC`, apiGroupID)
	if err != nil {
		return nil, fmt.Errorf("listing api definitions by group: %w", err)
	}
	defer rows.Close()
	return scanApiDefs(rows)
}

func (r *ApiDefinitionRepository) GetActiveVersionInGroup(ctx context.Context, apiGroupID uuid.UUID, excludeID uuid.UUID) (*model.ApiDefinition, error) {
	d, err := scanApiDef(r.pool.QueryRow(ctx,
		`SELECT `+apiDefColumns+`
		 FROM api_definitions
		 WHERE api_group_id = $1 AND id != $2 AND lifecycle_status = 'active'
		 ORDER BY created_at DESC LIMIT 1`, apiGroupID, excludeID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting active version in group: %w", err)
	}
	return d, nil
}

// GuardPlanDeletion excludes publication while the individual environments
// are cleaned up. No database row locks span gateway calls. A publisher
// takes the corresponding shared transaction lock in plans_guard.
// On success the caller must invoke release even if the request is canceled.
func (r *ApiDefinitionRepository) GuardPlanDeletion(ctx context.Context, id uuid.UUID) (release func(), open bool, err error) {
	// Cleanup uses the normal pool, including with MaxConns=1. Detach the
	// guard so a burst of deletes cannot occupy every slot while waiting
	// for more connections. Bound these extra connections and close them
	// rather than returning a connection with an uncertain lock to the pool.
	select {
	case r.deleteSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	pooled, err := r.pool.Acquire(ctx)
	if err != nil {
		<-r.deleteSlots
		return nil, false, err
	}
	conn := pooled.Hijack()
	closeGuard := func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = conn.Close(cleanup) // disconnect rolls back the guard transaction
		<-r.deleteSlots
	}
	defer func() {
		if release == nil {
			closeGuard()
		}
	}()
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, false, err
	}
	var acquired bool
	err = tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('plans:' || $1::uuid::text, 0))`, id).Scan(&acquired)
	if err != nil || !acquired {
		return nil, false, err
	}
	// Read after acquiring the lock, with a fresh statement snapshot.
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM plans WHERE api_definition_id=$1
        AND status<>'closed' AND (status<>'staging' OR published_once))`, id).Scan(&open)
	if err != nil || open {
		return nil, open, err
	}
	return closeGuard, false, nil
}
