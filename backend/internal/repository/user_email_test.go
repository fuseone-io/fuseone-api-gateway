// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// Only the email's own uniqueness is an email in use: another constraint
// is a failure of its own.
func TestOnlyTheEmailConstraintMeansAnEmailInUse(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&pgconn.PgError{Code: "23505", ConstraintName: "users_email_key"}, true},
		{&pgconn.PgError{Code: "23505", ConstraintName: "users_username_key"}, false},
		{&pgconn.PgError{Code: "23514", ConstraintName: "users_email_key"}, false},
		{errors.New("users_email_key"), false},
	} {
		if got := errors.Is(emailTaken(c.err), ErrEmailTaken); got != c.want {
			t.Errorf("%v: %v, want %v", c.err, got, c.want)
		}
	}
	if emailTaken(nil) != nil {
		t.Error("no error became one")
	}
}
