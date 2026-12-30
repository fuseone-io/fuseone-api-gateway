// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Commit only once the competing write waits on this transaction. Reads
// before that point still see the old account in the test database.
func whileAccountChanges(t *testing.T, pool *pgxpool.Pool, user uuid.UUID, changes []string, write func() int) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "SELECT id FROM users WHERE id=$1 FOR UPDATE", user); err != nil {
		t.Fatal(err)
	}
	for _, sql := range changes {
		if _, err := tx.Exec(ctx, sql, user); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan int, 1)
	go func() { done <- write() }()
	for {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
            WHERE datname=current_database() AND $1::int=ANY(pg_blocking_pids(pid)))`,
			int32(tx.Conn().PgConn().PID())).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case status := <-done:
			t.Fatalf("write finished before the account change, status %d", status)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case status := <-done:
		return status
	case <-ctx.Done():
		t.Fatal("write did not finish")
		return 0
	}
}

func sessionFixture(t *testing.T) (*authFixture, uuid.UUID, map[string]string, map[string]string) {
	t.Helper()
	f := newAuthFixture(t)
	user := f.user(t, "ana", oldPassword, true)
	login := map[string]string{"username": user.Username, "password": oldPassword}
	got := f.do(t, http.MethodPost, "/login", login)
	var data struct {
		Data struct {
			Refresh string `json:"refresh_token"`
		} `json:"data"`
	}
	if got.status != http.StatusOK || json.Unmarshal([]byte(got.body), &data) != nil || data.Data.Refresh == "" {
		t.Fatalf("could not start test session, status %d", got.status)
	}
	return f, user.ID, login, map[string]string{"refresh_token": data.Data.Refresh}
}

func TestSessionIssuanceObservesAccountChanges(t *testing.T) {
	const password = "UPDATE users SET password_hash='changed' WHERE id=$1"
	const revoke = "UPDATE refresh_tokens SET revoked_at=NOW() WHERE user_id=$1"
	for _, tc := range []struct {
		name, path string
		changes    []string
	}{
		{"password login", "/login", []string{password, revoke}},
		{"password refresh", "/refresh", []string{password, revoke}},
		{"revocation alone", "/refresh", []string{revoke}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, id, login, refresh := sessionFixture(t)
			body := refresh
			if tc.path == "/login" {
				body = login
			}
			status := whileAccountChanges(t, f.pool, id, tc.changes, func() int {
				return f.do(t, http.MethodPost, tc.path, body).status
			})
			var count int
			if err := f.pool.QueryRow(context.Background(), "SELECT count(*) FROM refresh_tokens WHERE user_id=$1 AND revoked_at IS NULL", id).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if status != http.StatusUnauthorized || count != 0 {
				t.Fatalf("status %d, active sessions %d, want 401 and zero", status, count)
			}
		})
	}
}

func TestSessionReplacementIsAtomic(t *testing.T) {
	f, _, _, refresh := sessionFixture(t)
	ctx := context.Background()
	// Fail only the replacement insert. Rollback must restore the original.
	if _, err := f.pool.Exec(ctx, `CREATE FUNCTION reject_new_session() RETURNS trigger LANGUAGE plpgsql AS
            $$ BEGIN RAISE EXCEPTION 'test insert failure'; END $$;
            CREATE TRIGGER block_new BEFORE INSERT ON refresh_tokens FOR EACH STATEMENT EXECUTE FUNCTION reject_new_session()`); err != nil {
		t.Fatal(err)
	}
	attempt := func() int { return f.do(t, http.MethodPost, "/refresh", refresh).status }
	if status := attempt(); status != http.StatusInternalServerError {
		t.Fatalf("failed replacement returned %d", status)
	}
	if _, err := f.pool.Exec(ctx, "DROP TRIGGER block_new ON refresh_tokens"); err != nil {
		t.Fatal(err)
	}
	if status := attempt(); status != http.StatusOK {
		t.Fatalf("retry after rollback returned %d", status)
	}
	if status := attempt(); status != http.StatusUnauthorized {
		t.Fatalf("previous session was not consumed, status %d", status)
	}
}

func TestTOTPChangesMatchTheOriginalFactor(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		path := "/api/auth/totp/enable"
		if enabled {
			path = "/api/auth/totp/disable"
		}
		t.Run(path, func(t *testing.T) {
			p := newSecurityAPI(t)
			id := p.user(testSecret, enabled)
			body := map[string]string{"password": oldPassword, "code": code(t, testSecret)}
			status := whileAccountChanges(t, p.pool, id, []string{
				"UPDATE users SET totp_secret='replacement' WHERE id=$1",
			}, func() int { return p.post(id, path, body).Code })
			got := readAccount(t, p.pool, id)
			if status != http.StatusConflict || got.TOTPSecret != "replacement" || got.TOTP != enabled {
				t.Fatalf("status %d, enabled flag preserved %t, newer factor preserved %t",
					status, got.TOTP == enabled, got.TOTPSecret == "replacement")
			}
		})
	}
}
