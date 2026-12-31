// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/migrations"
)

// schemaFixture is a database with a role, a person and a service account.
type schemaFixture struct {
	t                     *testing.T
	pool                  *pgxpool.Pool
	role, person, service uuid.UUID
}

func newSchemaFixture(t *testing.T) *schemaFixture {
	t.Helper()
	pool, _ := testdb.Pool(t)
	f := &schemaFixture{t: t, pool: pool}
	ctx := context.Background()
	if err := pool.QueryRow(ctx, `INSERT INTO roles (name, permissions) VALUES ('automation', '["routes:read"]') RETURNING id`).
		Scan(&f.role); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, display_name, password_hash, email, role_id)
		VALUES ('ana', 'Ana', 'hash', 'ana@example.com', $1) RETURNING id`, f.role).Scan(&f.person); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, display_name, role_id, kind, created_by)
		VALUES ('terrakube', 'Terrakube', $1, 'service', $2) RETURNING id`, f.role, f.person).Scan(&f.service); err != nil {
		t.Fatal(err)
	}
	return f
}

// refused runs sql and wants the database to refuse it.
func (f *schemaFixture) refused(what, sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err == nil {
		f.t.Errorf("%s: accepted", what)
	}
}

func (f *schemaFixture) kind(id uuid.UUID) string {
	f.t.Helper()
	var kind string
	if err := f.pool.QueryRow(context.Background(), `SELECT kind FROM users WHERE id = $1`, id).Scan(&kind); err != nil {
		f.t.Fatal(err)
	}
	return kind
}

// An account is a person unless created as a service account, and stays
// what it was created as.
func TestAccountKindIsFixedAtCreation(t *testing.T) {
	f := newSchemaFixture(t)
	ctx := context.Background()
	var passwordless uuid.UUID
	if err := f.pool.QueryRow(ctx, `INSERT INTO users (username, display_name, role_id)
		VALUES ('oauth-person', 'OAuth', $1) RETURNING id`, f.role).Scan(&passwordless); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[uuid.UUID]string{f.person: "person", passwordless: "person", f.service: "service"} {
		if got := f.kind(id); got != want {
			t.Errorf("%s: kind %q, want %q", id, got, want)
		}
	}
	f.refused("an unknown kind", `INSERT INTO users (username, display_name, role_id, kind) VALUES ('robot', 'R', $1, 'robot')`, f.role)
	f.refused("a person made a service account", `UPDATE users SET kind = 'service', password_hash = NULL, email = NULL WHERE id = $1`, f.person)
	f.refused("a service account made a person", `UPDATE users SET kind = 'person' WHERE id = $1`, f.service)
	f.refused("a service account renamed", `UPDATE users SET username = 'renamed' WHERE id = $1`, f.service)
	if got := f.kind(f.person); got != "person" {
		t.Errorf("person is now %q", got)
	}
}

// A service account holds none of a person's credentials, in the database
// itself.
func TestServiceAccountsHoldNoPersonCredentials(t *testing.T) {
	f := newSchemaFixture(t)
	for what, sql := range map[string]string{
		"a password":            `UPDATE users SET password_hash = 'hash' WHERE id = $1`,
		"an email":              `UPDATE users SET email = 'bot@example.com' WHERE id = $1`,
		"a TOTP secret":         `UPDATE users SET totp_secret = 'JBSWY3DPEHPK3PXP' WHERE id = $1`,
		"TOTP enabled":          `UPDATE users SET totp_enabled = TRUE WHERE id = $1`,
		"a refresh token":       `INSERT INTO refresh_tokens (user_id, token_hash, expires_at) VALUES ($1, 'h1', NOW() + interval '1 day')`,
		"an OAuth identity":     `INSERT INTO user_oauth_links (user_id, provider, provider_uid) VALUES ($1, 'github', 'bot')`,
		"a person's retirement": `UPDATE users SET retired_at = NOW(), is_active = FALSE WHERE id = $1`,
	} {
		id := f.service
		if what == "a person's retirement" {
			id = f.person
		}
		f.refused(what, sql, id)
	}
	f.refused("created with a password",
		`INSERT INTO users (username, display_name, role_id, kind, password_hash) VALUES ('bot2', 'B', $1, 'service', 'hash')`, f.role)
}

// Retiring is final: the account stays, inactive, and cannot come back.
func TestRetiringAServiceAccountIsFinal(t *testing.T) {
	f := newSchemaFixture(t)
	ctx := context.Background()
	f.refused("retired while active", `UPDATE users SET retired_at = NOW() WHERE id = $1`, f.service)
	if _, err := f.pool.Exec(ctx, `UPDATE users SET retired_at = NOW(), is_active = FALSE WHERE id = $1`, f.service); err != nil {
		t.Fatal(err)
	}
	f.refused("reactivated", `UPDATE users SET is_active = TRUE WHERE id = $1`, f.service)
	f.refused("unretired", `UPDATE users SET retired_at = NULL WHERE id = $1`, f.service)
	f.refused("its name taken", `INSERT INTO users (username, display_name, role_id) VALUES ('terrakube', 'T', $1)`, f.role)
}

// A service account outlives the person who created it.
func TestAServiceAccountOutlivesItsCreator(t *testing.T) {
	f := newSchemaFixture(t)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, f.person); err != nil {
		t.Fatal(err)
	}
	var createdBy *uuid.UUID
	var active bool
	if err := f.pool.QueryRow(ctx, `SELECT created_by, is_active FROM users WHERE id = $1`, f.service).
		Scan(&createdBy, &active); err != nil {
		t.Fatal(err)
	}
	if createdBy != nil || !active {
		t.Errorf("created_by %v, active %v", createdBy, active)
	}
}

// Who acted is recorded with each audit entry; an entry written without it
// is a person's, as every entry before service accounts was.
func TestAuditEntriesRecordTheActorsKind(t *testing.T) {
	f := newSchemaFixture(t)
	ctx := context.Background()
	var kind string
	if err := f.pool.QueryRow(ctx, `INSERT INTO audit_logs (user_id, user_name, action, resource_type, status)
		VALUES ($1, 'ana', 'update', 'route', 'success') RETURNING actor_kind`, f.person).Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "person" {
		t.Errorf("actor_kind %q", kind)
	}
	f.refused("an unknown actor kind", `INSERT INTO audit_logs (user_id, user_name, action, resource_type, status, actor_kind)
		VALUES ($1, 'x', 'update', 'route', 'success', 'robot')`, f.person)
}

// The way back of 000066 refuses to turn service accounts into people, and
// takes the schema back without them.
func TestTheWayBackRefusesServiceAccounts(t *testing.T) {
	down, err := migrations.FS.ReadFile("000066_api_tokens.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	f := newSchemaFixture(t)
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, string(down)); err == nil {
		t.Error("the way back ran over a service account")
	}
	_ = tx.Rollback(ctx)
	if got := f.kind(f.service); got != "service" {
		t.Errorf("service account is now %q", got)
	}

	empty, _ := testdb.Pool(t)
	tx, err = empty.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // only a probe
	if _, err := tx.Exec(ctx, string(down)); err != nil {
		t.Fatalf("the way back without service accounts: %v", err)
	}
	var columns int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM information_schema.columns
		WHERE table_name = 'users' AND column_name IN ('kind', 'description', 'created_by', 'retired_at')`).Scan(&columns); err != nil {
		t.Fatal(err)
	}
	if columns != 0 {
		t.Errorf("%d service account columns left", columns)
	}
}
