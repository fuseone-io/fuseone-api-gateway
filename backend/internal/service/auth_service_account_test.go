// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// A service account acts only with its tokens: no sign-in by password, no
// session, no refresh token and no single sign-on, whatever its role. A
// person without a password, made by single sign-on, still signs in so.
func TestServiceAccountsGetNoSession(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	users := repository.NewUserRepository(pool)
	cfg := &config.AuthConfig{JWTSecret: "s", JWTExpiryMinutes: 15, RefreshExpiryDays: 1}
	auth := NewAuthService(users, cfg)
	oauth := NewOAuthService(nil, users, auth, cfg, zap.NewNop())
	role, err := users.GetRoleByName(ctx, "admin")
	if err != nil || role == nil {
		t.Fatal(err)
	}
	var sa uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, display_name, role_id, kind)
		VALUES ('terrakube', 'Terrakube', $1, 'service') RETURNING id`, role.ID).Scan(&sa); err != nil {
		t.Fatal(err)
	}
	email := "sso@example.test"
	person := &model.User{Username: "sso", Email: &email, DisplayName: "sso", RoleID: role.ID, IsActive: true}
	if err := users.Create(ctx, person); err != nil {
		t.Fatal(err)
	}

	calls := 0
	real := compareHash
	compareHash = func(hash, password []byte) error { calls++; return real(hash, password) }
	t.Cleanup(func() { compareHash = real })
	if _, err := auth.Login(ctx, LoginRequest{Username: "terrakube", Password: "anything"}); !errors.Is(err, ErrInvalidCredentials) || calls != 1 {
		t.Errorf("sign-in as a service account: %v, %d comparisons", err, calls)
	}
	if err := auth.ConfirmOwner(ctx, sa, "anything", ""); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("confirming a service account: %v", err)
	}

	account, err := users.GetByID(ctx, sa)
	if err != nil || account == nil {
		t.Fatal(err)
	}
	if account.Kind != model.UserKindService {
		t.Errorf("kind %q", account.Kind)
	}
	next := &model.RefreshToken{ID: uuid.New(), UserID: sa, TokenHash: "h-sa", ExpiresAt: time.Now().Add(time.Hour)}
	if err := users.IssueRefreshToken(ctx, account, nil, next); err == nil {
		t.Error("a refresh token was issued to a service account")
	}
	var refresh int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, sa).Scan(&refresh); err != nil {
		t.Fatal(err)
	}
	if refresh != 0 {
		t.Errorf("%d refresh tokens for the service account", refresh)
	}

	if _, err := oauth.activeUser(ctx, sa); !errors.Is(err, ErrLinkedUserUnavailable) {
		t.Errorf("single sign-on as a service account: %v", err)
	}
	if u, err := oauth.activeUser(ctx, person.ID); err != nil || u.Kind != model.UserKindPerson {
		t.Errorf("single sign-on as a person: %v %v", u, err)
	}
}
