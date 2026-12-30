// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// Every sign-in compares one password hash, whether or not the account
// exists, so the answer's timing does not tell which usernames exist.
func TestLoginComparesAHashForEveryAccount(t *testing.T) {
	pool, _ := testdb.Pool(t)
	users := repository.NewUserRepository(pool)
	auth := NewAuthService(users, &config.AuthConfig{JWTSecret: "s", JWTExpiryMinutes: 15, RefreshExpiryDays: 1})
	role, err := users.GetRoleByName(context.Background(), "viewer")
	if err != nil || role == nil {
		t.Fatal(err)
	}
	email := "sso@example.test"
	// An account made by single sign-on has no password.
	if err := users.Create(context.Background(), &model.User{Username: "sso", Email: &email, DisplayName: "sso", RoleID: role.ID, IsActive: true}); err != nil {
		t.Fatal(err)
	}

	calls := 0
	real := compareHash
	compareHash = func(hash, password []byte) error {
		calls++
		if len(hash) == 0 {
			t.Fatal("compared against an empty hash")
		}
		return real(hash, password)
	}
	t.Cleanup(func() { compareHash = real })

	for _, name := range []string{"nobody", "sso"} {
		calls = 0
		_, err := auth.Login(context.Background(), LoginRequest{Username: name, Password: "whatever"})
		if !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("%s: %v", name, err)
		}
		if calls != 1 {
			t.Fatalf("%s: %d hash comparisons, want 1", name, calls)
		}
	}
}
