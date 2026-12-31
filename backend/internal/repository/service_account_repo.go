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

// ServiceAccountRepository keeps service accounts: accounts of kind service.
type ServiceAccountRepository struct {
	pool *pgxpool.Pool
}

func NewServiceAccountRepository(pool *pgxpool.Pool) *ServiceAccountRepository {
	return &ServiceAccountRepository{pool: pool}
}

var (
	// ErrServiceAccountSuspended: the account is suspended.
	ErrServiceAccountSuspended = errors.New("service account is suspended")
	// ErrServiceAccountRetired: the account is retired, for good.
	ErrServiceAccountRetired = errors.New("service account is retired")
	// ErrServiceAccountTokensActive: a token of the account is still live.
	ErrServiceAccountTokensActive = errors.New("service account has live tokens")
)

// ServiceAccountManagement is the permission to manage service accounts.
const ServiceAccountManagement = "service_accounts:write"

// RoleBeyondGrantor names a permission of a role that the person giving it
// to a service account does not hold.
type RoleBeyondGrantor struct{ Permission string }

func (e *RoleBeyondGrantor) Error() string {
	return "role grants a permission not held: " + e.Permission
}

const serviceAccountColumns = `u.id, u.username, u.display_name, u.description, u.role_id, r.name,
	u.is_active, u.retired_at, u.created_by, u.created_at, u.updated_at, r.permissions, c.username`

// serviceAccountJoins reads, next to the account u, its role r and its
// creator c, when that person still exists.
const serviceAccountJoins = `JOIN roles r ON r.id = u.role_id LEFT JOIN users c ON c.id = u.created_by`

func scanServiceAccount(row pgx.Row) (*model.ServiceAccount, error) {
	var a model.ServiceAccount
	var active bool
	err := row.Scan(&a.ID, &a.Username, &a.DisplayName, &a.Description, &a.RoleID, &a.RoleName,
		&active, &a.RetiredAt, &a.CreatedBy, &a.CreatedAt, &a.UpdatedAt, &a.RolePermissions, &a.CreatedByUsername)
	if err != nil {
		return nil, err
	}
	// A JSON null in a legacy role means no grants. Both APIs promise an array.
	if a.RolePermissions == nil {
		a.RolePermissions = []string{}
	}
	switch {
	case a.RetiredAt != nil:
		a.Status = model.ServiceAccountRetired
	case !active:
		a.Status = model.ServiceAccountSuspended
	default:
		a.Status = model.ServiceAccountActive
	}
	return &a, nil
}

// grantorRole is the current role of the person managing service accounts,
// locked as tokenRole locks it: ErrTokenIssuerDenied unless that person is
// active and the role still grants service_accounts:write.
func grantorRole(ctx context.Context, tx pgx.Tx, by uuid.UUID) ([]string, error) {
	current, err := tokenRole(ctx, tx, by)
	if errors.Is(err, ErrTokenOwnerMissing) || errors.Is(err, ErrTokenOwnerInactive) {
		return nil, ErrTokenIssuerDenied
	}
	if err != nil {
		return nil, err
	}
	if !model.GrantsPermission(current, ServiceAccountManagement) {
		return nil, ErrTokenIssuerDenied
	}
	return current, nil
}

// checkRoleWithin locks role and requires each of its permissions to be
// held both by the session and by the grantor's current role.
func checkRoleWithin(ctx context.Context, tx pgx.Tx, role uuid.UUID, session, grantor []string) error {
	var permissions []string
	err := tx.QueryRow(ctx, "SELECT permissions FROM roles WHERE id=$1 FOR SHARE", role).Scan(&permissions)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRoleNotFound
	}
	if err != nil {
		return err
	}
	for _, p := range permissions {
		if !within([]string{p}, session, grantor) {
			return &RoleBeyondGrantor{p}
		}
	}
	return nil
}

func (r *ServiceAccountRepository) inTx(ctx context.Context, f func(pgx.Tx) error) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op after commit
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Create makes an active service account created by `by`, whose session
// holds session. Its role must stay within both the session and by's
// current role. ErrUsernameTaken when any account holds the name, even a
// retired one; ErrRoleNotFound; *RoleBeyondGrantor; ErrTokenIssuerDenied.
func (r *ServiceAccountRepository) Create(ctx context.Context, by uuid.UUID, session []string, req *model.CreateServiceAccountRequest) (*model.ServiceAccount, error) {
	var a *model.ServiceAccount
	err := r.inTx(ctx, func(tx pgx.Tx) error {
		grantor, err := grantorRole(ctx, tx, by)
		if err != nil {
			return err
		}
		if err := checkRoleWithin(ctx, tx, req.RoleID, session, grantor); err != nil {
			return err
		}
		a, err = scanServiceAccount(tx.QueryRow(ctx, `WITH u AS (
				INSERT INTO users (username, display_name, description, role_id, kind, is_active, created_by)
				VALUES ($1, $2, $3, $4, 'service', TRUE, $5) RETURNING *)
			SELECT `+serviceAccountColumns+` FROM u `+serviceAccountJoins,
			req.Username, req.DisplayName, req.Description, req.RoleID, by))
		if err != nil {
			return accountRefused(err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}

// Get is the service account id names, or nil: a person is none.
func (r *ServiceAccountRepository) Get(ctx context.Context, id uuid.UUID) (*model.ServiceAccount, error) {
	return readServiceAccount(ctx, r.pool, id)
}

func readServiceAccount(ctx context.Context, q queryRower, id uuid.UUID) (*model.ServiceAccount, error) {
	a, err := scanServiceAccount(q.QueryRow(ctx, `SELECT `+serviceAccountColumns+`
		FROM users u `+serviceAccountJoins+` WHERE u.id = $1 AND u.kind = 'service'`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading a service account: %w", err)
	}
	return a, nil
}

// List is every service account, retired ones included, by name.
func (r *ServiceAccountRepository) List(ctx context.Context) ([]model.ServiceAccount, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+serviceAccountColumns+`
		FROM users u `+serviceAccountJoins+` WHERE u.kind = 'service' ORDER BY u.username`)
	if err != nil {
		return nil, fmt.Errorf("listing service accounts: %w", err)
	}
	defer rows.Close()
	out := []model.ServiceAccount{}
	for rows.Next() {
		a, err := scanServiceAccount(rows)
		if err != nil {
			return nil, fmt.Errorf("reading a service account: %w", err)
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// lockAccount locks the service account id names against issuance and
// other changes until the transaction ends: nil when there is none.
func lockAccount(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*model.ServiceAccount, error) {
	// Lock the user alone. If another transaction changes role_id while
	// we wait, a join in the locking query can lose the row. Read the
	// role in a new statement after acquiring the lock.
	var locked uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM users WHERE id = $1 AND kind = 'service' FOR UPDATE`, id).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return readServiceAccount(ctx, tx, locked)
}

// Update applies the changes sent by `by`, whose session holds session: a
// nil field is kept, and Status is active or suspended. A role given, or
// an account made active again, must stay within both the session and by's
// current role. It returns nil when there is no such account;
// ErrServiceAccountRetired, ErrRoleNotFound, *RoleBeyondGrantor or
// ErrTokenIssuerDenied when refused. was is the status it had.
func (r *ServiceAccountRepository) Update(ctx context.Context, id, by uuid.UUID, session []string, req *model.UpdateServiceAccountRequest) (a *model.ServiceAccount, was string, err error) {
	err = r.inTx(ctx, func(tx pgx.Tx) error {
		grantor, err := grantorRole(ctx, tx, by)
		if err != nil {
			return err
		}
		current, err := lockAccount(ctx, tx, id)
		if err != nil || current == nil {
			return err
		}
		was = current.Status
		if was == model.ServiceAccountRetired {
			return ErrServiceAccountRetired
		}
		active := current.Status == model.ServiceAccountActive
		if req.Status != nil {
			active = *req.Status == model.ServiceAccountActive
		}
		role := current.RoleID
		if req.RoleID != nil {
			role = *req.RoleID
		}
		reactivated := active && current.Status != model.ServiceAccountActive
		if req.RoleID != nil || reactivated {
			if err := checkRoleWithin(ctx, tx, role, session, grantor); err != nil {
				return err
			}
		}
		a, err = scanServiceAccount(tx.QueryRow(ctx, `WITH u AS (
				UPDATE users SET display_name = COALESCE($2, display_name), description = COALESCE($3, description),
					role_id = $4, is_active = $5, updated_at = NOW()
				WHERE id = $1 RETURNING *)
			SELECT `+serviceAccountColumns+` FROM u `+serviceAccountJoins,
			id, req.DisplayName, req.Description, role, active))
		if err != nil {
			return accountRefused(err)
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return a, was, nil
}

// Retire ends the service account for good, by `by`: its name stays
// taken. A retired account is answered as it is. It returns nil when there
// is no such account; ErrServiceAccountTokensActive while a token of the
// account is neither revoked nor expired; ErrTokenIssuerDenied.
// The boolean reports whether this call actually retired the account.
func (r *ServiceAccountRepository) Retire(ctx context.Context, id, by uuid.UUID) (*model.ServiceAccount, bool, error) {
	var changed bool
	var a *model.ServiceAccount
	err := r.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := grantorRole(ctx, tx, by); err != nil {
			return err
		}
		// An issuance holds the account FOR SHARE until it commits: the
		// lock waits for it, and the next statement sees its token.
		current, err := lockAccount(ctx, tx, id)
		if err != nil || current == nil || current.Status == model.ServiceAccountRetired {
			a = current
			return err
		}
		var live bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM api_tokens WHERE owner_id = $1
			AND revoked_at IS NULL AND expires_at > clock_timestamp())`, id).Scan(&live); err != nil {
			return err
		}
		if live {
			return ErrServiceAccountTokensActive
		}
		a, err = scanServiceAccount(tx.QueryRow(ctx, `WITH u AS (
				UPDATE users SET is_active = FALSE, retired_at = NOW(), updated_at = NOW()
				WHERE id = $1 RETURNING *)
			SELECT `+serviceAccountColumns+` FROM u `+serviceAccountJoins, id))
		changed = err == nil
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return a, changed, nil
}

// AssignableRoles are the roles `by`, whose session holds session, may give
// a service account now: those whose every permission both the session and
// by's current role hold, by name. ErrTokenIssuerDenied unless by may
// manage service accounts.
func (r *ServiceAccountRepository) AssignableRoles(ctx context.Context, by uuid.UUID, session []string) ([]model.AssignableRole, error) {
	var out []model.AssignableRole
	err := r.inTx(ctx, func(tx pgx.Tx) error {
		grantor, err := grantorRole(ctx, tx, by)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id, name, description, permissions FROM roles ORDER BY name, id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		out = []model.AssignableRole{}
		for rows.Next() {
			var role model.AssignableRole
			if err := rows.Scan(&role.ID, &role.Name, &role.Description, &role.Permissions); err != nil {
				return err
			}
			if role.Permissions == nil {
				role.Permissions = []string{}
			}
			if within(role.Permissions, session, grantor) {
				out = append(out, role)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// within reports whether session and grantor both hold every permission.
func within(permissions, session, grantor []string) bool {
	for _, p := range permissions {
		if !model.GrantsPermission(session, p) || !model.GrantsPermission(grantor, p) {
			return false
		}
	}
	return true
}
