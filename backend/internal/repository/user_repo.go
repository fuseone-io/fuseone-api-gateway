// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/model"
)

type UserRepository struct {
	pool *pgxpool.Pool
}

func NewUserRepository(pool *pgxpool.Pool) *UserRepository {
	return &UserRepository{pool: pool}
}

const userSelectColumns = `u.id, u.username, u.email, u.display_name, u.password_hash,
	u.role_id, r.name as role_name, u.is_active, u.avatar_url,
	u.totp_secret, u.totp_enabled, u.last_login_at, u.created_at, u.updated_at, u.kind`

func scanUser(row pgx.Row, extra ...any) (*model.User, error) {
	var u model.User
	fields := []any{
		&u.ID, &u.Username, &u.Email, &u.DisplayName, &u.PasswordHash,
		&u.RoleID, &u.RoleName, &u.IsActive, &u.AvatarURL,
		&u.TOTPSecret, &u.TOTPEnabled, &u.LastLoginAt, &u.CreatedAt, &u.UpdatedAt, &u.Kind,
	}
	if err := row.Scan(append(fields, extra...)...); err != nil {
		return nil, err
	}
	return &u, nil
}

func (r *UserRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.User, error) {
	query := fmt.Sprintf(`SELECT %s FROM users u JOIN roles r ON r.id = u.role_id WHERE u.id = $1`, userSelectColumns)
	user, err := scanUser(r.pool.QueryRow(ctx, query, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting user by id: %w", err)
	}
	return user, nil
}

// GetPersonByID is the person with id, or nil: a service account is not
// one.
func (r *UserRepository) GetPersonByID(ctx context.Context, id uuid.UUID) (*model.User, error) {
	query := fmt.Sprintf(`SELECT %s FROM users u JOIN roles r ON r.id = u.role_id
		WHERE u.id = $1 AND u.kind = 'person'`, userSelectColumns)
	user, err := scanUser(r.pool.QueryRow(ctx, query, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting person by id: %w", err)
	}
	return user, nil
}

// GetByIDWithRolePermissions reads the user and the current role from
// the same snapshot. The role may have changed since the session began.
func (r *UserRepository) GetByIDWithRolePermissions(ctx context.Context, id uuid.UUID) (*model.User, []string, error) {
	query := fmt.Sprintf(`SELECT %s, r.permissions FROM users u JOIN roles r ON r.id = u.role_id WHERE u.id = $1`, userSelectColumns)
	var permissions []string
	user, err := scanUser(r.pool.QueryRow(ctx, query, id), &permissions)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("getting user and current role: %w", err)
	}
	return user, permissions, nil
}

func (r *UserRepository) GetByUsername(ctx context.Context, username string) (*model.User, error) {
	query := fmt.Sprintf(`SELECT %s FROM users u JOIN roles r ON r.id = u.role_id WHERE u.username = $1`, userSelectColumns)
	user, err := scanUser(r.pool.QueryRow(ctx, query, username))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting user by username: %w", err)
	}
	return user, nil
}

func (r *UserRepository) GetByEmail(ctx context.Context, email string) (*model.User, error) {
	query := fmt.Sprintf(`SELECT %s FROM users u JOIN roles r ON r.id = u.role_id WHERE u.email = $1`, userSelectColumns)
	user, err := scanUser(r.pool.QueryRow(ctx, query, email))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting user by email: %w", err)
	}
	return user, nil
}

// List is a page of people, newest first: service accounts are listed
// apart.
func (r *UserRepository) List(ctx context.Context, page, pageSize int) ([]model.User, int, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	offset := (page - 1) * pageSize

	var total int
	err := r.pool.QueryRow(ctx, "SELECT COUNT(*) FROM users WHERE kind = 'person'").Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("counting users: %w", err)
	}

	query := fmt.Sprintf(`SELECT %s FROM users u JOIN roles r ON r.id = u.role_id
		WHERE u.kind = 'person' ORDER BY u.created_at DESC LIMIT $1 OFFSET $2`, userSelectColumns)
	rows, err := r.pool.Query(ctx, query, pageSize, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("listing users: %w", err)
	}
	defer rows.Close()

	var users []model.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scanning user: %w", err)
		}
		users = append(users, *u)
	}

	return users, total, nil
}

// Create inserts u. ErrUsernameTaken or ErrEmailTaken when another
// account holds the name; ErrRoleNotFound when the role does not exist.
func (r *UserRepository) Create(ctx context.Context, u *model.User) error {
	return accountRefused(createUser(ctx, r.pool, u))
}

func createUser(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, u *model.User) error {
	query := `INSERT INTO users (username, email, display_name, password_hash, role_id, is_active)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id, created_at, updated_at, kind`
	return db.QueryRow(ctx, query,
		u.Username, u.Email, u.DisplayName, u.PasswordHash, u.RoleID, u.IsActive,
	).Scan(&u.ID, &u.CreatedAt, &u.UpdatedAt, &u.Kind)
}

// ErrEmailTaken: another account holds the email.
var ErrEmailTaken = errors.New("email already in use")

// usersEmailKey is the uniqueness of users.email (000001).
const usersEmailKey = "users_email_key"

// emailTaken is ErrEmailTaken for a violation of the email's uniqueness,
// err otherwise.
func emailTaken(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == usersEmailKey {
		return ErrEmailTaken
	}
	return err
}

// ErrUsernameTaken: another account holds the username.
var ErrUsernameTaken = errors.New("username already in use")

// ErrRoleNotFound: the role given does not exist.
var ErrRoleNotFound = errors.New("role not found")

// The uniqueness of users.username and the reference of users.role_id (000001).
const (
	usersUsernameKey = "users_username_key"
	usersRoleFKey    = "users_role_id_fkey"
)

// accountRefused tells a write the constraints of users refused:
// ErrUsernameTaken, ErrEmailTaken or ErrRoleNotFound; err otherwise.
func accountRefused(err error) error {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return err
	}
	switch {
	case pg.Code == "23505" && pg.ConstraintName == usersUsernameKey:
		return ErrUsernameTaken
	case pg.Code == "23503" && pg.ConstraintName == usersRoleFKey:
		return ErrRoleNotFound
	}
	return emailTaken(err)
}

// AccountChanges are the fields an administrator edits; a nil field is
// kept. Email is written only when SetEmail, a nil Email clearing it.
type AccountChanges struct {
	Username    *string
	DisplayName *string
	SetEmail    bool
	Email       *string
	RoleID      *uuid.UUID
	IsActive    *bool
}

// UpdateAccount writes the changes to a person alone, in one statement: the avatar,
// the password, TOTP, and any field not changed are left as they are,
// whatever changed them meanwhile. It returns whether the account exists
// and, if so, whether it is active once changed; ErrUsernameTaken,
// ErrEmailTaken or ErrRoleNotFound when the change is refused.
func (r *UserRepository) UpdateAccount(ctx context.Context, id uuid.UUID, ch AccountChanges) (found, active bool, err error) {
	err = r.pool.QueryRow(ctx, `UPDATE users SET username = COALESCE($2, username),
		display_name = COALESCE($3, display_name),
		email = CASE WHEN $4 THEN $5 ELSE email END,
		role_id = COALESCE($6, role_id), is_active = COALESCE($7, is_active), updated_at = NOW()
		WHERE id = $1 AND kind = 'person' RETURNING is_active`,
		id, ch.Username, ch.DisplayName, ch.SetEmail, ch.Email, ch.RoleID, ch.IsActive).Scan(&active)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, accountRefused(err)
	}
	return true, active, nil
}

// UpdateOwnProfile sets what users edit of their own account, and nothing
// else: a concurrent change to the role, the state, the password or TOTP
// is never written back. A nil email clears it; a nil avatar keeps it.
// It reports whether the user exists; ErrEmailTaken when another account
// holds the email.
func (r *UserRepository) UpdateOwnProfile(ctx context.Context, id uuid.UUID, displayName string, email, avatar *string) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE users SET display_name = $2, email = $3,
		avatar_url = COALESCE($4, avatar_url), updated_at = NOW() WHERE id = $1`, id, displayName, email, avatar)
	if err != nil {
		return false, emailTaken(err)
	}
	return tag.RowsAffected() == 1, nil
}

// UpdateDisplayNameAndEmail sets the user's display name and email, each
// only when not empty, and nothing else. It reports whether the user
// exists; ErrEmailTaken when another account holds the email.
func (r *UserRepository) UpdateDisplayNameAndEmail(ctx context.Context, id uuid.UUID, displayName, email string) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE users SET display_name = COALESCE(NULLIF($2, ''), display_name),
		email = COALESCE(NULLIF($3, ''), email), updated_at = NOW() WHERE id = $1`, id, displayName, email)
	if err != nil {
		return false, emailTaken(err)
	}
	return tag.RowsAffected() == 1, nil
}

// ResetPassword sets the password hash and ends every session of the
// person, in one transaction: both or neither. It reports whether the
// person exists.
func (r *UserRepository) ResetPassword(ctx context.Context, id uuid.UUID, hash string) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op once committed
	tag, err := tx.Exec(ctx, "UPDATE users SET password_hash = $2, updated_at = NOW() WHERE id = $1 AND kind = 'person'", id, hash)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() != 1 {
		return false, nil
	}
	if _, err := tx.Exec(ctx, revokeUserTokens, id); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

func (r *UserRepository) UpdateLastLogin(ctx context.Context, id uuid.UUID) error {
	_, err := r.pool.Exec(ctx, "UPDATE users SET last_login_at = NOW() WHERE id = $1", id)
	return err
}

// ErrAccountChanged: the account is no longer as it was read; nothing
// was written.
var ErrAccountChanged = errors.New("the account changed meanwhile")

// ChangePassword sets the password hash next in place of current, and
// ends every session of the user, in one transaction: both or neither.
// ErrAccountChanged when the hash is no longer current.
func (r *UserRepository) ChangePassword(ctx context.Context, id uuid.UUID, current, next string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op once committed
	tag, err := tx.Exec(ctx, `UPDATE users SET password_hash = $3, updated_at = NOW()
		WHERE id = $1 AND password_hash = $2`, id, current, next)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrAccountChanged
	}
	if _, err := tx.Exec(ctx, revokeUserTokens, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SetTOTPSecret stores secret, not enabled yet, unless TOTP is enabled
// (false: nothing written).
func (r *UserRepository) SetTOTPSecret(ctx context.Context, id uuid.UUID, secret string) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE users SET totp_secret = $2, totp_enabled = FALSE, updated_at = NOW()
		WHERE id = $1 AND NOT totp_enabled`, id, secret)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// EnableTOTP enables TOTP with secret, only while secret is the one stored
// and TOTP is not enabled (false: nothing written).
func (r *UserRepository) EnableTOTP(ctx context.Context, id uuid.UUID, secret string) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE users SET totp_enabled = TRUE, updated_at = NOW()
		WHERE id = $1 AND totp_secret = $2 AND totp_secret <> '' AND NOT totp_enabled`, id, secret)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// DisableTOTP must not erase a replacement factor, even if its owner
// kept the same password.
func (r *UserRepository) DisableTOTP(ctx context.Context, id uuid.UUID, passwordHash, secret string) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE users SET totp_secret = '', totp_enabled = FALSE, updated_at = NOW()
		WHERE id = $1 AND totp_enabled AND password_hash = $2 AND totp_secret = $3`, id, passwordHash, secret)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// Delete deletes the person with id, if there is one.
func (r *UserRepository) Delete(ctx context.Context, id uuid.UUID) error {
	_, err := r.DeletePerson(ctx, id)
	return err
}

// DeletePerson deletes the person with id, and reports whether there was
// one: a service account is retired, never deleted.
func (r *UserRepository) DeletePerson(ctx context.Context, id uuid.UUID) (bool, error) {
	tag, err := r.pool.Exec(ctx, "DELETE FROM users WHERE id = $1 AND kind = 'person'", id)
	return tag.RowsAffected() == 1, err
}

// ListWithSearch is a page of people, newest first, whose username, email
// or display name contains search: service accounts are listed apart.
func (r *UserRepository) ListWithSearch(ctx context.Context, search string, page, pageSize int) ([]model.User, int, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	offset := (page - 1) * pageSize

	var total int
	var args []interface{}
	countQuery := "SELECT COUNT(*) FROM users u WHERE u.kind = 'person'"
	listQuery := fmt.Sprintf(`SELECT %s FROM users u JOIN roles r ON r.id = u.role_id WHERE u.kind = 'person'`, userSelectColumns)

	if search != "" {
		filter := " AND (u.username ILIKE $1 OR u.email ILIKE $1 OR u.display_name ILIKE $1)"
		pattern := "%" + search + "%"
		args = append(args, pattern)
		countQuery += filter
		listQuery += filter
		listQuery += " ORDER BY u.created_at DESC LIMIT $2 OFFSET $3"
		args = append(args, pageSize, offset)
	} else {
		listQuery += " ORDER BY u.created_at DESC LIMIT $1 OFFSET $2"
		args = append(args, pageSize, offset)
	}

	if search != "" {
		err := r.pool.QueryRow(ctx, countQuery, "%"+search+"%").Scan(&total)
		if err != nil {
			return nil, 0, fmt.Errorf("counting users: %w", err)
		}
	} else {
		err := r.pool.QueryRow(ctx, countQuery).Scan(&total)
		if err != nil {
			return nil, 0, fmt.Errorf("counting users: %w", err)
		}
	}

	rows, err := r.pool.Query(ctx, listQuery, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("listing users: %w", err)
	}
	defer rows.Close()

	var users []model.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scanning user: %w", err)
		}
		users = append(users, *u)
	}

	return users, total, nil
}

// Roles

func (r *UserRepository) GetRoleByID(ctx context.Context, id uuid.UUID) (*model.Role, error) {
	var role model.Role
	var permJSON []byte
	err := r.pool.QueryRow(ctx,
		"SELECT id, name, description, permissions, is_system, created_at, updated_at FROM roles WHERE id = $1", id,
	).Scan(&role.ID, &role.Name, &role.Description, &permJSON, &role.IsSystem, &role.CreatedAt, &role.UpdatedAt)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting role: %w", err)
	}
	json.Unmarshal(permJSON, &role.Permissions)
	return &role, nil
}

func (r *UserRepository) GetRoleByName(ctx context.Context, name string) (*model.Role, error) {
	var role model.Role
	var permJSON []byte
	err := r.pool.QueryRow(ctx,
		"SELECT id, name, description, permissions, is_system, created_at, updated_at FROM roles WHERE name = $1", name,
	).Scan(&role.ID, &role.Name, &role.Description, &permJSON, &role.IsSystem, &role.CreatedAt, &role.UpdatedAt)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting role by name: %w", err)
	}
	json.Unmarshal(permJSON, &role.Permissions)
	return &role, nil
}

func (r *UserRepository) ListRoles(ctx context.Context) ([]model.Role, error) {
	rows, err := r.pool.Query(ctx,
		"SELECT id, name, description, permissions, is_system, created_at, updated_at FROM roles ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("listing roles: %w", err)
	}
	defer rows.Close()

	var roles []model.Role
	for rows.Next() {
		var role model.Role
		var permJSON []byte
		if err := rows.Scan(&role.ID, &role.Name, &role.Description, &permJSON, &role.IsSystem, &role.CreatedAt, &role.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scanning role: %w", err)
		}
		json.Unmarshal(permJSON, &role.Permissions)
		roles = append(roles, role)
	}
	return roles, nil
}

func (r *UserRepository) CreateRole(ctx context.Context, role *model.Role) error {
	permJSON, err := json.Marshal(role.Permissions)
	if err != nil {
		return fmt.Errorf("marshaling permissions: %w", err)
	}
	query := `INSERT INTO roles (name, description, permissions)
		VALUES ($1, $2, $3) RETURNING id, created_at, updated_at`
	return r.pool.QueryRow(ctx, query, role.Name, role.Description, permJSON).
		Scan(&role.ID, &role.CreatedAt, &role.UpdatedAt)
}

func (r *UserRepository) UpdateRole(ctx context.Context, role *model.Role) error {
	permJSON, err := json.Marshal(role.Permissions)
	if err != nil {
		return fmt.Errorf("marshaling permissions: %w", err)
	}
	_, err = r.pool.Exec(ctx,
		`UPDATE roles SET name = $2, description = $3, permissions = $4, updated_at = NOW() WHERE id = $1`,
		role.ID, role.Name, role.Description, permJSON)
	return err
}

func (r *UserRepository) DeleteRole(ctx context.Context, id uuid.UUID) error {
	_, err := r.pool.Exec(ctx, "DELETE FROM roles WHERE id = $1", id)
	return err
}

func (r *UserRepository) CountUsersWithRole(ctx context.Context, roleID uuid.UUID) (int, error) {
	var count int
	err := r.pool.QueryRow(ctx, "SELECT COUNT(*) FROM users WHERE role_id = $1", roleID).Scan(&count)
	return count, err
}

// Refresh Tokens

const insertRefreshToken = "INSERT INTO refresh_tokens (id, user_id, token_hash, expires_at) VALUES ($1, $2, $3, $4)"

// CreateRefreshToken inserts a fixture directly. Authentication uses IssueRefreshToken.
func (r *UserRepository) CreateRefreshToken(ctx context.Context, rt *model.RefreshToken) error {
	_, err := r.pool.Exec(ctx, insertRefreshToken, rt.ID, rt.UserID, rt.TokenHash, rt.ExpiresAt)
	return err
}

// IssueRefreshToken serializes issuance with ChangePassword. Both take
// the account lock first. If issuance wins, the password change revokes
// the new token too. Otherwise we must still match the account read
// before signing, and a refresh must consume a live token exactly once.
func (r *UserRepository) IssueRefreshToken(ctx context.Context, user *model.User, previous, next *model.RefreshToken) error {
	if next.UserID != user.ID || (previous != nil && previous.UserID != user.ID) {
		return ErrAccountChanged
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op once committed

	var id uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id FROM users
        WHERE id = $1 AND kind = 'person' AND is_active AND username = $2 AND role_id = $3
          AND password_hash IS NOT DISTINCT FROM $4
          AND totp_enabled = $5 AND (NOT totp_enabled OR totp_secret = $6)
        FOR NO KEY UPDATE`, user.ID, user.Username, user.RoleID, user.PasswordHash, user.TOTPEnabled, user.TOTPSecret).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAccountChanged
	}
	if err != nil {
		return err
	}

	if previous != nil {
		tag, err := tx.Exec(ctx, `UPDATE refresh_tokens SET revoked_at = clock_timestamp()
            WHERE id = $1 AND user_id = $2 AND token_hash = $3
              AND revoked_at IS NULL AND expires_at > clock_timestamp()`, previous.ID, id, previous.TokenHash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrAccountChanged
		}
	}
	if _, err = tx.Exec(ctx, insertRefreshToken, next.ID, id, next.TokenHash, next.ExpiresAt); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (r *UserRepository) GetRefreshToken(ctx context.Context, tokenHash string) (*model.RefreshToken, error) {
	var rt model.RefreshToken
	err := r.pool.QueryRow(ctx,
		"SELECT id, user_id, token_hash, expires_at, created_at, revoked_at FROM refresh_tokens WHERE token_hash = $1 AND revoked_at IS NULL",
		tokenHash,
	).Scan(&rt.ID, &rt.UserID, &rt.TokenHash, &rt.ExpiresAt, &rt.CreatedAt, &rt.RevokedAt)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting refresh token: %w", err)
	}
	return &rt, nil
}

func (r *UserRepository) RevokeRefreshToken(ctx context.Context, tokenHash string) error {
	_, err := r.pool.Exec(ctx, "UPDATE refresh_tokens SET revoked_at = NOW() WHERE token_hash = $1", tokenHash)
	return err
}

const revokeUserTokens = "UPDATE refresh_tokens SET revoked_at = NOW() WHERE user_id = $1 AND revoked_at IS NULL"

func (r *UserRepository) RevokeAllUserTokens(ctx context.Context, userID uuid.UUID) error {
	_, err := r.pool.Exec(ctx, revokeUserTokens, userID)
	return err
}
