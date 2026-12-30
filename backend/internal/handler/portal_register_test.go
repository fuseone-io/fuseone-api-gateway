// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// registration serves the portal's sign-up over a real database.
type registration struct {
	t    *testing.T
	pool *pgxpool.Pool
	r    *gin.Engine
	logs *observer.ObservedLogs
}

func newRegistration(t *testing.T) *registration {
	t.Helper()
	gin.SetMode(gin.TestMode)
	pool, _ := testdb.Pool(t)
	users := repository.NewUserRepository(pool)
	auth := service.NewAuthService(users, &config.AuthConfig{JWTSecret: "test-secret-for-registration",
		JWTExpiryMinutes: 15, RefreshExpiryDays: 1})
	core, logs := observer.New(zap.DebugLevel)
	h := NewPortalHandler(repository.NewPortalRepository(pool), users, nil, auth, nil, zap.New(core))
	r := gin.New()
	r.POST("/register", h.Register)
	return &registration{t: t, pool: pool, r: r, logs: logs}
}

func (p *registration) register(username, email string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(gin.H{"username": username, "email": email, "password": "secret-123", "full_name": "X"})
	req := httptest.NewRequest(http.MethodPost, "/register", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	p.r.ServeHTTP(w, req)
	return w
}

func (p *registration) exec(sql string, args ...any) {
	p.t.Helper()
	if _, err := p.pool.Exec(context.Background(), sql, args...); err != nil {
		p.t.Fatal(err)
	}
}

func (p *registration) count(sql string, args ...any) int {
	p.t.Helper()
	var n int
	if err := p.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		p.t.Fatal(err)
	}
	return n
}

// refused checks an answer of 409 with the portal's reason, and that it
// carries no session.
func refusedWith(t *testing.T, w *httptest.ResponseRecorder, reason string) {
	t.Helper()
	var got struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Error.Message != reason {
		t.Fatalf("got %d %s, want 409 %q", w.Code, w.Body, reason)
	}
	if strings.Contains(w.Body.String(), "token") {
		t.Fatalf("a refused registration got a session: %s", w.Body)
	}
}

// internalFailure checks a generic 500 whose detail reached the log only.
func (p *registration) internalFailure(w *httptest.ResponseRecorder, what string) {
	p.t.Helper()
	if w.Code != http.StatusInternalServerError {
		p.t.Fatalf("%s: %d %s, want 500", what, w.Code, w.Body)
	}
	if body := strings.ToLower(w.Body.String()); strings.Contains(body, "synthetic") || strings.Contains(body, "sqlstate") ||
		strings.Contains(body, "column") || strings.Contains(body, "constraint") || strings.Contains(body, "token") {
		p.t.Fatalf("%s: the answer tells the failure: %s", what, w.Body)
	}
	if p.logs.FilterFieldKey("error").Len() == 0 {
		p.t.Fatalf("%s: the failure was not logged", what)
	}
}

// whileInserting inserts an account in a transaction, runs register
// while it is open, and commits once register waits on it: register's
// checks found no account, its insert meets the one committed.
func (p *registration) whileInserting(username, email string, register func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t := p.t
	t.Helper()
	ctx := context.Background()
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `INSERT INTO users (username, email, display_name, password_hash, role_id, is_active)
		SELECT $1, $2, 'First', 'hash-1', id, TRUE FROM roles WHERE name = 'developer'`, username, email); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- register() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query ILIKE 'INSERT INTO users%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case w := <-done:
			t.Fatalf("the registration did not meet the account being created: %d %s", w.Code, w.Body)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the registration never reached the account being created")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case w := <-done:
		return w
	case <-time.After(10 * time.Second):
		t.Fatal("the registration did not finish")
		return nil
	}
}

// A name taken between the checks and the insert is refused as one taken
// before: the same 409, one account, no session.
func TestRegisterRaceIsAConflict(t *testing.T) {
	for _, c := range []struct {
		name, username, email, reason string
	}{
		{"username", "ana", "other@example.com", "username already taken"},
		{"email", "other", "ana@example.com", "email already registered"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newRegistration(t)
			w := p.whileInserting(c.username, c.email, func() *httptest.ResponseRecorder {
				return p.register("ana", "ana@example.com")
			})
			refusedWith(t, w, c.reason)
			if n := p.count(`SELECT COUNT(*) FROM users WHERE username = 'ana' OR email = 'ana@example.com'`); n != 1 {
				t.Fatalf("accounts: %d, want 1", n)
			}
			if n := p.count(`SELECT COUNT(*) FROM refresh_tokens`); n != 0 {
				t.Fatalf("sessions issued: %d", n)
			}
		})
	}
}

// Registrations at once of one name: one account, the others refused
// without a session.
func TestRegisterAtOnceCreatesOneAccount(t *testing.T) {
	for _, c := range []struct {
		name, reason string
		account      func(i int) (string, string)
	}{
		{"username", "username already taken", func(i int) (string, string) {
			return "ana", "ana" + string(rune('a'+i)) + "@example.com"
		}},
		{"email", "email already registered", func(i int) (string, string) {
			return "ana" + string(rune('a'+i)), "ana@example.com"
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newRegistration(t)
			const n = 8
			answers := make([]*httptest.ResponseRecorder, n)
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range n {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					answers[i] = p.register(c.account(i))
				}()
			}
			close(start)
			wg.Wait()
			created := 0
			for _, w := range answers {
				if w.Code == http.StatusCreated {
					created++
					continue
				}
				refusedWith(t, w, c.reason)
			}
			if created != 1 {
				t.Fatalf("registrations accepted: %d, want 1", created)
			}
			if got := p.count(`SELECT COUNT(*) FROM users WHERE username LIKE 'ana%'`); got != 1 {
				t.Fatalf("accounts: %d, want 1", got)
			}
			if got := p.count(`SELECT COUNT(DISTINCT user_id) FROM refresh_tokens`); got > 1 {
				t.Fatalf("accounts with sessions: %d", got)
			}
		})
	}
}

// A failure of the checks is not taken for a free name.
func TestRegisterCheckFailureIsInternal(t *testing.T) {
	p := newRegistration(t)
	p.exec(`ALTER TABLE users RENAME COLUMN avatar_url TO avatar_moved`)
	p.internalFailure(p.register("ana", "ana@example.com"), "checks")
	if n := p.count(`SELECT COUNT(*) FROM users WHERE username = 'ana'`); n != 0 {
		t.Fatalf("accounts created: %d", n)
	}
}

// Any other failure of the insert is told in general terms.
func TestRegisterInsertFailureIsInternal(t *testing.T) {
	p := newRegistration(t)
	p.exec(`CREATE FUNCTION synthetic_failure() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'synthetic storage failure'; END $$`)
	p.exec(`CREATE TRIGGER synthetic_failure BEFORE INSERT ON users FOR EACH STATEMENT EXECUTE FUNCTION synthetic_failure()`)
	p.internalFailure(p.register("ana", "ana@example.com"), "insert")
}

// A name taken before is refused by the checks, as it always was.
func TestRegisterTakenBeforeIsAConflict(t *testing.T) {
	p := newRegistration(t)
	if w := p.register("ana", "ana@example.com"); w.Code != http.StatusCreated {
		t.Fatalf("registering: %d %s", w.Code, w.Body)
	}
	refusedWith(t, p.register("ana", "other@example.com"), "username already taken")
	refusedWith(t, p.register("other", "ana@example.com"), "email already registered")
	if n := p.count(`SELECT COUNT(*) FROM users WHERE username IN ('ana', 'other')`); n != 1 {
		t.Fatalf("accounts: %d, want 1", n)
	}
}
