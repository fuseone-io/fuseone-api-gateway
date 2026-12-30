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
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/model"
)

// APITokenRepository keeps API tokens: only their hash, never the token.
type APITokenRepository struct {
	pool *pgxpool.Pool
}

func NewAPITokenRepository(pool *pgxpool.Pool) *APITokenRepository {
	return &APITokenRepository{pool: pool}
}

const apiTokenColumns = `t.id, t.name, t.description, t.owner_id, u.username, t.created_by, t.prefix,
	t.permissions, t.expires_at, t.last_used_at, t.last_used_ip, t.revoked_at, t.revoked_by, t.created_at`

func scanAPIToken(row pgx.Row) (*model.APIToken, error) {
	var t model.APIToken
	err := row.Scan(&t.ID, &t.Name, &t.Description, &t.OwnerID, &t.OwnerUsername, &t.CreatedBy, &t.Prefix,
		&t.Permissions, &t.ExpiresAt, &t.LastUsedAt, &t.LastUsedIP, &t.RevokedAt, &t.RevokedBy, &t.CreatedAt)
	if err != nil {
		return nil, err
	}
	t.Status = t.StatusAt(time.Now())
	return &t, nil
}

// Create stores a token by its hash.
func (r *APITokenRepository) Create(ctx context.Context, owner, createdBy uuid.UUID, req *model.CreateAPITokenRequest, prefix, hash string) (*model.APIToken, error) {
	row := r.pool.QueryRow(ctx, `WITH t AS (
			INSERT INTO api_tokens (name, description, owner_id, created_by, token_hash, prefix, permissions, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING *)
		SELECT `+apiTokenColumns+` FROM t JOIN users u ON u.id = t.owner_id`,
		req.Name, req.Description, owner, createdBy, hash, prefix, req.Permissions, req.ExpiresAt)
	t, err := scanAPIToken(row)
	if err != nil {
		return nil, fmt.Errorf("storing an API token: %w", err)
	}
	return t, nil
}

// Get is a token by its ID, or nil.
func (r *APITokenRepository) Get(ctx context.Context, id uuid.UUID) (*model.APIToken, error) {
	t, err := scanAPIToken(r.pool.QueryRow(ctx, `SELECT `+apiTokenColumns+`
		FROM api_tokens t JOIN users u ON u.id = t.owner_id WHERE t.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading an API token: %w", err)
	}
	return t, nil
}

// ListByOwner is owner's tokens, newest first, revoked ones included.
func (r *APITokenRepository) ListByOwner(ctx context.Context, owner uuid.UUID) ([]model.APIToken, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+apiTokenColumns+`
		FROM api_tokens t JOIN users u ON u.id = t.owner_id
		WHERE t.owner_id = $1 ORDER BY t.created_at DESC, t.id`, owner)
	if err != nil {
		return nil, fmt.Errorf("listing API tokens: %w", err)
	}
	defer rows.Close()
	tokens := []model.APIToken{}
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			return nil, fmt.Errorf("listing API tokens: %w", err)
		}
		tokens = append(tokens, *t)
	}
	return tokens, rows.Err()
}

// Revoke marks a token revoked by `by`, once: revoking it again keeps the
// first revocation. It returns the token, or nil when there is none.
func (r *APITokenRepository) Revoke(ctx context.Context, id, by uuid.UUID) (*model.APIToken, error) {
	t, err := scanAPIToken(r.pool.QueryRow(ctx, `WITH t AS (
			UPDATE api_tokens SET revoked_at = COALESCE(revoked_at, NOW()),
				revoked_by = CASE WHEN revoked_at IS NULL THEN $2 ELSE revoked_by END
			WHERE id = $1 RETURNING *)
		SELECT `+apiTokenColumns+` FROM t JOIN users u ON u.id = t.owner_id`, id, by))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("revoking an API token: %w", err)
	}
	return t, nil
}

// AuthenticateToken is who token acts as, or nil when it is unknown,
// revoked, expired, or its owner is inactive. A use is recorded at most
// once a minute, in the same statement.
func (r *APITokenRepository) AuthenticateToken(ctx context.Context, token, ip string) (*model.APITokenIdentity, error) {
	var id model.APITokenIdentity
	err := r.pool.QueryRow(ctx, `WITH hit AS (
			SELECT t.id, t.name, t.permissions, u.id AS user_id, u.username, r.name AS role, r.permissions AS role_permissions
			FROM api_tokens t JOIN users u ON u.id = t.owner_id JOIN roles r ON r.id = u.role_id
			WHERE t.token_hash = $1 AND t.revoked_at IS NULL AND t.expires_at > NOW() AND u.is_active),
		used AS (
			UPDATE api_tokens a SET last_used_at = NOW(), last_used_ip = $2 FROM hit
			WHERE a.id = hit.id AND (a.last_used_at IS NULL OR a.last_used_at < NOW() - interval '1 minute'))
		SELECT id, name, permissions, user_id, username, role, role_permissions FROM hit`,
		model.HashAPIToken(token), ip).Scan(&id.TokenID, &id.TokenName, &id.TokenPermissions,
		&id.UserID, &id.Username, &id.Role, &id.RolePermissions)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("authenticating an API token: %w", err)
	}
	return &id, nil
}
