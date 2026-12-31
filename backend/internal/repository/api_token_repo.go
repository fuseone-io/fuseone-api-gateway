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
	t.permissions, t.expires_at, t.last_used_at, t.last_used_ip, t.revoked_at, t.revoked_by, t.created_at, u.kind`

func scanAPIToken(row pgx.Row) (*model.APIToken, error) {
	var t model.APIToken
	err := row.Scan(&t.ID, &t.Name, &t.Description, &t.OwnerID, &t.OwnerUsername, &t.CreatedBy, &t.Prefix,
		&t.Permissions, &t.ExpiresAt, &t.LastUsedAt, &t.LastUsedIP, &t.RevokedAt, &t.RevokedBy, &t.CreatedAt, &t.OwnerKind)
	if err != nil {
		return nil, err
	}
	t.Status = t.StatusAt(time.Now())
	return &t, nil
}

var (
	ErrTokenOwnerMissing  = errors.New("owner not found")
	ErrTokenOwnerInactive = errors.New("owner is inactive")
	ErrTokenIssuerDenied  = errors.New("token issuer lacks current authority")
	ErrTokenExpiry        = errors.New("expires_at must be in the future")
)

// TokenPermissionDenied names a requested permission missing at issuance.
type TokenPermissionDenied struct{ Permission string }

func (e *TokenPermissionDenied) Error() string {
	return "permission not held: " + e.Permission
}

// Lock the person's account first. A new statement after that lock sees
// the role actually assigned, even when the account changed while we
// waited. Keep both shared locks until the grant commits. A service
// account is no person: ErrTokenOwnerMissing.
func tokenRole(ctx context.Context, tx pgx.Tx, id uuid.UUID) ([]string, error) {
	var role uuid.UUID
	var active bool
	err := tx.QueryRow(ctx, "SELECT role_id, is_active FROM users WHERE id=$1 AND kind='person' FOR SHARE", id).Scan(&role, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTokenOwnerMissing
	}
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, ErrTokenOwnerInactive
	}
	var permissions []string
	err = tx.QueryRow(ctx, "SELECT permissions FROM roles WHERE id=$1 FOR SHARE", role).Scan(&permissions)
	return permissions, err
}

// The session has already authorized the request. Require the same
// authority in the database before creating a long-lived credential.
func checkTokenGrant(ctx context.Context, tx pgx.Tx, owner, issuer uuid.UUID, permissions []string) error {
	if issuer != owner {
		current, err := tokenRole(ctx, tx, issuer)
		if errors.Is(err, ErrTokenOwnerMissing) || errors.Is(err, ErrTokenOwnerInactive) {
			return ErrTokenIssuerDenied
		}
		if err != nil {
			return err
		}
		if !model.GrantsPermission(current, "users:write") {
			return ErrTokenIssuerDenied
		}
		if err := checkRequestedPermissions(current, permissions); err != nil {
			return err
		}
	}
	current, err := tokenRole(ctx, tx, owner)
	if err != nil {
		return err
	}
	return checkRequestedPermissions(current, permissions)
}

func checkRequestedPermissions(current, requested []string) error {
	for _, p := range requested {
		if !model.GrantsPermission(current, p) {
			return &TokenPermissionDenied{p}
		}
	}
	return nil
}

// Create checks the current grant and stores the token by its hash atomically.
func (r *APITokenRepository) Create(ctx context.Context, owner, createdBy uuid.UUID, req *model.CreateAPITokenRequest, prefix, hash string) (*model.APIToken, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op after commit
	if err := checkTokenGrant(ctx, tx, owner, createdBy, req.Permissions); err != nil {
		return nil, err
	}
	return insertToken(ctx, tx, owner, createdBy, req, prefix, hash)
}

// CreateForServiceAccount checks, in this order of locks, that the issuer
// is an active person whose current role grants service_accounts:write and
// every permission requested, and that the service account is active with
// a current role granting them; then stores the token by its hash, all
// atomically. ErrTokenOwnerMissing when account is no service account,
// ErrServiceAccountRetired, ErrServiceAccountSuspended,
// ErrTokenIssuerDenied or *TokenPermissionDenied when refused.
func (r *APITokenRepository) CreateForServiceAccount(ctx context.Context, account, issuer uuid.UUID, req *model.CreateAPITokenRequest, prefix, hash string) (*model.APIToken, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op after commit
	grantor, err := grantorRole(ctx, tx, issuer)
	if err != nil {
		return nil, err
	}
	if err := checkRequestedPermissions(grantor, req.Permissions); err != nil {
		return nil, err
	}
	// Shared with other issuances; a suspension, a role change or a
	// retirement waits for this token, or this issuance sees it.
	var role uuid.UUID
	var active, retired bool
	err = tx.QueryRow(ctx, `SELECT role_id, is_active, retired_at IS NOT NULL FROM users
		WHERE id=$1 AND kind='service' FOR SHARE`, account).Scan(&role, &active, &retired)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, ErrTokenOwnerMissing
	case err != nil:
		return nil, err
	case retired:
		return nil, ErrServiceAccountRetired
	case !active:
		return nil, ErrServiceAccountSuspended
	}
	var current []string
	if err := tx.QueryRow(ctx, "SELECT permissions FROM roles WHERE id=$1 FOR SHARE", role).Scan(&current); err != nil {
		return nil, err
	}
	if err := checkRequestedPermissions(current, req.Permissions); err != nil {
		return nil, err
	}
	return insertToken(ctx, tx, account, issuer, req, prefix, hash)
}

// insertToken stores the token and commits tx.
func insertToken(ctx context.Context, tx pgx.Tx, owner, createdBy uuid.UUID, req *model.CreateAPITokenRequest, prefix, hash string) (*model.APIToken, error) {
	row := tx.QueryRow(ctx, `WITH t AS (
			INSERT INTO api_tokens (name, description, owner_id, created_by, token_hash, prefix, permissions, expires_at)
			SELECT $1, $2, $3, $4, $5, $6, $7, $8 WHERE $8::timestamptz > clock_timestamp() RETURNING *)
		SELECT `+apiTokenColumns+` FROM t JOIN users u ON u.id = t.owner_id`,
		req.Name, req.Description, owner, createdBy, hash, prefix, req.Permissions, req.ExpiresAt)
	t, err := scanAPIToken(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTokenExpiry
	}
	if err != nil {
		return nil, fmt.Errorf("storing an API token: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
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

// ListByOwner is the person owner's tokens, newest first, revoked ones
// included: none for a service account, whose tokens are listed apart.
func (r *APITokenRepository) ListByOwner(ctx context.Context, owner uuid.UUID) ([]model.APIToken, error) {
	return r.list(ctx, owner, model.UserKindPerson)
}

// ListByServiceAccount is the service account's tokens, newest first,
// revoked and expired ones included.
func (r *APITokenRepository) ListByServiceAccount(ctx context.Context, account uuid.UUID) ([]model.APIToken, error) {
	return r.list(ctx, account, model.UserKindService)
}

func (r *APITokenRepository) list(ctx context.Context, owner uuid.UUID, kind string) ([]model.APIToken, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+apiTokenColumns+`
		FROM api_tokens t JOIN users u ON u.id = t.owner_id
		WHERE t.owner_id = $1 AND u.kind = $2 ORDER BY t.created_at DESC, t.id`, owner, kind)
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
	return revoke(ctx, r.pool, id, nil, by)
}

// RevokeForServiceAccount is Revoke of a token of the service account
// alone, by a person whose current role grants service_accounts:write: nil,
// and nothing written, for a token of anyone else; ErrTokenIssuerDenied.
func (r *APITokenRepository) RevokeForServiceAccount(ctx context.Context, id, account, by uuid.UUID) (*model.APIToken, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op after commit
	if _, err := grantorRole(ctx, tx, by); err != nil {
		return nil, err
	}
	t, err := revoke(ctx, tx, id, &account, by)
	if err != nil || t == nil {
		return t, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return t, nil
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func revoke(ctx context.Context, q queryRower, id uuid.UUID, account *uuid.UUID, by uuid.UUID) (*model.APIToken, error) {
	t, err := scanAPIToken(q.QueryRow(ctx, `WITH t AS (
			UPDATE api_tokens a SET revoked_at = COALESCE(a.revoked_at, NOW()),
				revoked_by = CASE WHEN a.revoked_at IS NULL THEN $2 ELSE a.revoked_by END
			WHERE a.id = $1 AND ($3::uuid IS NULL OR (a.owner_id = $3 AND EXISTS (
				SELECT 1 FROM users s WHERE s.id = $3 AND s.kind = 'service')))
			RETURNING a.*)
		SELECT `+apiTokenColumns+` FROM t JOIN users u ON u.id = t.owner_id`, id, by, account))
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
			SELECT t.id, t.name, t.permissions, u.id AS user_id, u.username, r.name AS role, r.permissions AS role_permissions, u.kind
			FROM api_tokens t JOIN users u ON u.id = t.owner_id JOIN roles r ON r.id = u.role_id
			WHERE t.token_hash = $1 AND t.revoked_at IS NULL AND t.expires_at > NOW() AND u.is_active),
		used AS (
			UPDATE api_tokens a SET last_used_at = NOW(), last_used_ip = $2 FROM hit
			WHERE a.id = hit.id AND (a.last_used_at IS NULL OR a.last_used_at < NOW() - interval '1 minute'))
		SELECT id, name, permissions, user_id, username, role, role_permissions, kind FROM hit`,
		model.HashAPIToken(token), ip).Scan(&id.TokenID, &id.TokenName, &id.TokenPermissions,
		&id.UserID, &id.Username, &id.Role, &id.RolePermissions, &id.OwnerKind)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("authenticating an API token: %w", err)
	}
	return &id, nil
}
