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

// An Event API's promotion has no API: uuid.Nil.
const promotionRequestColumns = `id, COALESCE(api_definition_id, '00000000-0000-0000-0000-000000000000'), event_api_id,
	source_env_id, target_env_id,
	status, definition_snapshot, diff_summary, requested_by,
	reviewed_by, review_comment, requested_at, reviewed_at, deployed_at,
	target_previous_state, target_previous_snapshot, target_previous_promotion_id,
	rolled_back_by, rolled_back_at`

type PromotionRequestRepository struct {
	pool *pgxpool.Pool
}

func NewPromotionRequestRepository(pool *pgxpool.Pool) *PromotionRequestRepository {
	return &PromotionRequestRepository{pool: pool}
}

func scanPromotionRequest(row pgx.Row) (*model.PromotionRequest, error) {
	var p model.PromotionRequest
	err := row.Scan(&p.ID, &p.ApiDefinitionID, &p.EventApiID, &p.SourceEnvID, &p.TargetEnvID,
		&p.Status, &p.DefinitionSnapshot, &p.DiffSummary, &p.RequestedBy,
		&p.ReviewedBy, &p.ReviewComment, &p.RequestedAt, &p.ReviewedAt, &p.DeployedAt,
		&p.TargetPrevious, &p.TargetPreviousSnapshot, &p.TargetPreviousPromotionID,
		&p.RolledBackBy, &p.RolledBackAt)
	return &p, err
}

func scanPromotionRequests(rows pgx.Rows) ([]model.PromotionRequest, error) {
	var result []model.PromotionRequest
	for rows.Next() {
		var p model.PromotionRequest
		if err := rows.Scan(&p.ID, &p.ApiDefinitionID, &p.EventApiID, &p.SourceEnvID, &p.TargetEnvID,
			&p.Status, &p.DefinitionSnapshot, &p.DiffSummary, &p.RequestedBy,
			&p.ReviewedBy, &p.ReviewComment, &p.RequestedAt, &p.ReviewedAt, &p.DeployedAt,
			&p.TargetPrevious, &p.TargetPreviousSnapshot, &p.TargetPreviousPromotionID,
			&p.RolledBackBy, &p.RolledBackAt); err != nil {
			return nil, fmt.Errorf("scanning promotion request: %w", err)
		}
		result = append(result, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing promotion requests: %w", err)
	}
	return result, nil
}

// Create inserts a new promotion request.
func (r *PromotionRequestRepository) Create(ctx context.Context, p *model.PromotionRequest) error {
	return r.create(ctx, r.pool, p)
}

func (r *PromotionRequestRepository) create(ctx context.Context, q rowQuerier, p *model.PromotionRequest) error {
	snapshotJSON, _ := json.Marshal(json.RawMessage(p.DefinitionSnapshot))
	var diffJSON []byte
	if p.DiffSummary != nil {
		diffJSON = p.DiffSummary
	}
	var apiDefinition *uuid.UUID
	if p.ApiDefinitionID != uuid.Nil {
		apiDefinition = &p.ApiDefinitionID
	}

	err := q.QueryRow(ctx,
		`INSERT INTO promotion_requests (api_definition_id, event_api_id, source_env_id, target_env_id, status, definition_snapshot, diff_summary, requested_by)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		 RETURNING `+promotionRequestColumns,
		apiDefinition, p.EventApiID, p.SourceEnvID, p.TargetEnvID, p.Status, snapshotJSON, diffJSON, p.RequestedBy,
	).Scan(&p.ID, &p.ApiDefinitionID, &p.EventApiID, &p.SourceEnvID, &p.TargetEnvID,
		&p.Status, &p.DefinitionSnapshot, &p.DiffSummary, &p.RequestedBy,
		&p.ReviewedBy, &p.ReviewComment, &p.RequestedAt, &p.ReviewedAt, &p.DeployedAt,
		&p.TargetPrevious, &p.TargetPreviousSnapshot, &p.TargetPreviousPromotionID,
		&p.RolledBackBy, &p.RolledBackAt)
	if err != nil {
		return fmt.Errorf("creating promotion request: %w", err)
	}
	return nil
}

// GetByID returns a single promotion request.
func (r *PromotionRequestRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.PromotionRequest, error) {
	p, err := scanPromotionRequest(r.pool.QueryRow(ctx,
		`SELECT `+promotionRequestColumns+` FROM promotion_requests WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting promotion request: %w", err)
	}
	return p, nil
}

// List returns promotion requests with optional filters: an API's, an
// Event API's.
func (r *PromotionRequestRepository) List(ctx context.Context, status string, apiDefID, eventApiID *uuid.UUID) ([]model.PromotionRequest, error) {
	query := `SELECT ` + promotionRequestColumns + ` FROM promotion_requests WHERE 1=1`
	args := []interface{}{}
	argIdx := 1

	if status != "" {
		query += fmt.Sprintf(` AND status = $%d`, argIdx)
		args = append(args, status)
		argIdx++
	}
	if apiDefID != nil {
		query += fmt.Sprintf(` AND api_definition_id = $%d`, argIdx)
		args = append(args, *apiDefID)
		argIdx++
	}
	if eventApiID != nil {
		query += fmt.Sprintf(` AND event_api_id = $%d`, argIdx)
		args = append(args, *eventApiID)
		argIdx++
	}

	query += ` ORDER BY requested_at DESC`

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing promotion requests: %w", err)
	}
	defer rows.Close()
	return scanPromotionRequests(rows)
}

// SetReviewed records the review of a pending promotion. A review that
// read it pending, finishing after another one, is refused: it would undo
// the other's decision, or reopen a promotion executed since.
func (r *PromotionRequestRepository) SetReviewed(ctx context.Context, id uuid.UUID, status string, reviewedBy uuid.UUID, comment string) error {
	tag, err := r.pool.Exec(ctx,
		`UPDATE promotion_requests SET status = $1, reviewed_by = $2, review_comment = $3, reviewed_at = NOW()
		 WHERE id = $4 AND status = 'pending'`,
		status, reviewedBy, comment, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("promotion request is no longer pending: it was reviewed meanwhile")
	}
	return nil
}

// MarkDeployed marks an approved promotion as deployed, in tx, the
// transaction of its deployment, with what the target held before:
// previous is the API's deployment there before it, nil without one. It
// reports false, changing nothing, when the promotion is no longer approved.
func (r *PromotionRequestRepository) MarkDeployed(ctx context.Context, tx pgx.Tx, id uuid.UUID, previous *model.ApiDeployment) (bool, error) {
	if previous == nil {
		return r.MarkDeployedOver(ctx, tx, id, false, nil, nil)
	}
	return r.MarkDeployedOver(ctx, tx, id, true, previous.DefinitionSnapshot, previous.PromotionRequestID)
}

// MarkDeployedOver is MarkDeployed with what the target held before given
// as it is: whether it had a deployment, the deployment's snapshot (nil:
// not known) and the promotion it was of.
func (r *PromotionRequestRepository) MarkDeployedOver(ctx context.Context, tx pgx.Tx, id uuid.UUID, deployed bool, previousSnapshot json.RawMessage, previousPromotion *uuid.UUID) (bool, error) {
	var state *string
	var snapshot []byte
	var promotion *uuid.UUID
	switch {
	case !deployed:
		s := model.TargetPreviousNone
		state = &s
	case previousSnapshot != nil:
		s := model.TargetPreviousSnapshot
		state, snapshot, promotion = &s, previousSnapshot, previousPromotion
	}
	tag, err := tx.Exec(ctx, `UPDATE promotion_requests
		SET status = 'deployed', deployed_at = NOW(), target_previous_state = $2,
			target_previous_snapshot = $3, target_previous_promotion_id = $4
		WHERE id = $1 AND status = 'approved'`, id, state, snapshot, promotion)
	if err != nil {
		return false, fmt.Errorf("marking promotion as deployed: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// MarkRolledBack marks a deployed promotion as rolled back by by, in tx, the
// transaction of the rollback's deployment. It reports false, changing
// nothing, when the promotion is no longer deployed.
func (r *PromotionRequestRepository) MarkRolledBack(ctx context.Context, tx pgx.Tx, id, by uuid.UUID) (bool, error) {
	tag, err := tx.Exec(ctx, `UPDATE promotion_requests
		SET status = 'rolled_back', rolled_back_by = $2, rolled_back_at = NOW()
		WHERE id = $1 AND status = 'deployed'`, id, by)
	if err != nil {
		return false, fmt.Errorf("marking promotion as rolled back: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// SetFailed marks an approved promotion as failed: one deployed meanwhile,
// by another execution, stays deployed.
func (r *PromotionRequestRepository) SetFailed(ctx context.Context, id uuid.UUID) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE promotion_requests SET status = 'failed' WHERE id = $1 AND status = 'approved'`, id)
	return err
}

// GetPublished reads a promotion in tx, the transaction of its deployment,
// as it commits: what the caller returns once it has, without another
// read that a request canceled meanwhile would fail.
func (r *PromotionRequestRepository) GetPublished(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*model.PromotionRequest, error) {
	p, err := scanPromotionRequest(tx.QueryRow(ctx,
		`SELECT `+promotionRequestColumns+` FROM promotion_requests WHERE id = $1`, id))
	if err != nil {
		return nil, fmt.Errorf("reading the promotion: %w", err)
	}
	return p, nil
}
