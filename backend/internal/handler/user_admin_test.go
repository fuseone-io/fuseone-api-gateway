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
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/crypto/bcrypt"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// adminAPI serves the user administration routes over a real database, as
// the administrator.
type adminAPI struct {
	t       *testing.T
	pool    *pgxpool.Pool
	r       *gin.Engine
	logs    *observer.ObservedLogs
	admin   uuid.UUID
	mu      sync.Mutex
	retired []uuid.UUID
}

func newAdminAPI(t *testing.T) *adminAPI {
	t.Helper()
	pool, _ := testdb.Pool(t)
	core, logs := observer.New(zap.DebugLevel)
	p := &adminAPI{t: t, pool: pool, logs: logs}
	if err := pool.QueryRow(context.Background(), `SELECT id FROM users WHERE username = 'admin'`).Scan(&p.admin); err != nil {
		t.Fatal(err)
	}
	h := NewUserHandler(repository.NewUserRepository(pool),
		middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop()), zap.New(core))
	h.OnAccountDisabled(func(_ context.Context, id uuid.UUID) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.retired = append(p.retired, id)
	})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	as := func(c *gin.Context) { c.Set(string(middleware.UserIDKey), p.admin) }
	users := r.Group("/api/users", as)
	users.GET("", h.List)
	users.GET("/:id", h.Get)
	users.POST("", h.Create)
	users.PUT("/:id", h.Update)
	users.POST("/:id/reset-password", h.ResetPassword)
	users.DELETE("/:id", h.Delete)
	p.r = r
	return p
}

func (p *adminAPI) do(method, path string, body any) *httptest.ResponseRecorder {
	p.t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	p.r.ServeHTTP(w, req)
	return w
}

func (p *adminAPI) exec(sql string, args ...any) {
	p.t.Helper()
	if _, err := p.pool.Exec(context.Background(), sql, args...); err != nil {
		p.t.Fatal(err)
	}
}

func (p *adminAPI) retiredOnes() []uuid.UUID {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]uuid.UUID(nil), p.retired...)
}

func (p *adminAPI) session(id uuid.UUID) {
	p.t.Helper()
	p.exec(`INSERT INTO refresh_tokens (user_id, token_hash, expires_at) VALUES ($1, $2, NOW() + interval '1 day')`,
		id, "session-"+id.String())
}

func (p *adminAPI) liveSessions(id uuid.UUID) int {
	p.t.Helper()
	var n int
	if err := p.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1 AND revoked_at IS NULL`, id).Scan(&n); err != nil {
		p.t.Fatal(err)
	}
	return n
}

// failWrites makes every update of table fail, with a message that must
// not reach the answer.
func (p *adminAPI) failWrites(table string) {
	p.t.Helper()
	p.exec(`CREATE FUNCTION synthetic_failure() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'synthetic storage failure'; END $$`)
	p.exec(`CREATE TRIGGER synthetic_failure BEFORE UPDATE ON ` + table + ` FOR EACH STATEMENT EXECUTE FUNCTION synthetic_failure()`)
}

func (p *adminAPI) generic(w *httptest.ResponseRecorder, what string) {
	p.t.Helper()
	if w.Code != http.StatusInternalServerError {
		p.t.Fatalf("%s: %d %s, want 500", what, w.Code, w.Body)
	}
	if body := strings.ToLower(w.Body.String()); strings.Contains(body, "synthetic") || strings.Contains(body, "sqlstate") ||
		strings.Contains(body, "column") || strings.Contains(body, "constraint") {
		p.t.Fatalf("%s: the answer tells the failure: %s", what, w.Body)
	}
	if p.logs.FilterFieldKey("error").Len() == 0 {
		p.t.Fatalf("%s: the failure was not logged", what)
	}
}

// whileHeld holds the user's row with change, runs edit while it is held,
// and commits once edit waits for the row: an edit that read the account
// before writing it would write the old values back.
func whileHeld(t *testing.T, pool *pgxpool.Pool, user uuid.UUID, change string, edit func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE users SET `+change+` WHERE id = $1`, user); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- edit() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query ILIKE 'UPDATE users%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case w := <-done:
			t.Fatalf("the edit did not wait for the row held: %d %s", w.Code, w.Body)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the edit never reached the row held")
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
		t.Fatal("the edit did not finish")
		return nil
	}
}

// An edit writes the fields it sends alone: the avatar, and a role or a
// state changed meanwhile, are kept.
func TestAdminEditKeepsWhatItDoesNotSend(t *testing.T) {
	p := newAdminAPI(t)
	ana := newAccount(t, p.pool, "ana", "developer")
	admin := roleID(t, p.pool, "admin")
	w := whileHeld(t, p.pool, ana, `avatar_url = 'https://img.example/new', role_id = '`+admin.String()+`', is_active = FALSE`,
		func() *httptest.ResponseRecorder {
			return p.do("PUT", "/api/users/"+ana.String(), gin.H{"display_name": "Ana Lima"})
		})
	if w.Code != http.StatusOK {
		t.Fatalf("editing: %d %s", w.Code, w.Body)
	}
	got := readAccount(t, p.pool, ana)
	if got.Name != "Ana Lima" || got.Avatar != "https://img.example/new" || got.Role != admin || got.Active {
		t.Fatalf("after editing: %+v", got)
	}
}

// Even an edit that sends every field it has never writes the avatar.
func TestAdminEditNeverWritesTheAvatar(t *testing.T) {
	p := newAdminAPI(t)
	ana := newAccount(t, p.pool, "ana", "developer")
	developer := roleID(t, p.pool, "developer")
	w := whileHeld(t, p.pool, ana, `avatar_url = 'https://img.example/new'`, func() *httptest.ResponseRecorder {
		return p.do("PUT", "/api/users/"+ana.String(), gin.H{"username": "ana", "email": "ana@example.com",
			"display_name": "Ana Lima", "role_id": developer, "is_active": true})
	})
	if w.Code != http.StatusOK {
		t.Fatalf("editing: %d %s", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, ana); got.Avatar != "https://img.example/new" || got.Name != "Ana Lima" {
		t.Fatalf("after editing: %+v", got)
	}
}

func TestAdminEditSetsAndClearsWhatItSends(t *testing.T) {
	p := newAdminAPI(t)
	ana := newAccount(t, p.pool, "ana", "developer")
	admin := roleID(t, p.pool, "admin")
	w := p.do("PUT", "/api/users/"+ana.String(), gin.H{"username": "ana.lima", "email": "", "role_id": admin, "is_active": false})
	if w.Code != http.StatusOK {
		t.Fatalf("editing: %d %s", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, ana); got.Username != "ana.lima" || got.Email != "<none>" || got.Role != admin || got.Active ||
		got.Name != "ana" {
		t.Fatalf("after editing: %+v", got)
	}
	var answered struct {
		Data struct {
			Username string `json:"username"`
			Hash     string `json:"password_hash"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &answered); err != nil || answered.Data.Username != "ana.lima" ||
		strings.Contains(w.Body.String(), "hash-1") {
		t.Fatalf("answer: %s", w.Body)
	}
}

func TestAdminEditRefusesWhatCannotBeWritten(t *testing.T) {
	p := newAdminAPI(t)
	ana := newAccount(t, p.pool, "ana", "developer")
	newAccount(t, p.pool, "rui", "developer")
	before := readAccount(t, p.pool, ana)
	for _, c := range []struct {
		name string
		body gin.H
		code int
		want string
	}{
		{"empty username", gin.H{"username": " "}, http.StatusBadRequest, ""},
		{"empty display name", gin.H{"display_name": ""}, http.StatusBadRequest, ""},
		{"unreadable role", gin.H{"role_id": "nope"}, http.StatusBadRequest, ""},
		{"role gone", gin.H{"role_id": uuid.New()}, http.StatusBadRequest, ""},
		{"username in use", gin.H{"username": "rui"}, http.StatusConflict, `"USERNAME_TAKEN"`},
		{"email in use", gin.H{"email": "rui@example.com"}, http.StatusConflict, `"EMAIL_TAKEN"`},
	} {
		w := p.do("PUT", "/api/users/"+ana.String(), c.body)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s: %d %s, want %d %s", c.name, w.Code, w.Body, c.code, c.want)
		}
		if body := strings.ToLower(w.Body.String()); strings.Contains(body, "sqlstate") || strings.Contains(body, "constraint") {
			t.Errorf("%s: the answer tells the failure: %s", c.name, w.Body)
		}
	}
	if got := readAccount(t, p.pool, ana); got != before {
		t.Fatalf("a refused edit changed the account: %+v", got)
	}
	if w := p.do("PUT", "/api/users/"+uuid.New().String(), gin.H{"display_name": "x"}); w.Code != http.StatusNotFound {
		t.Fatalf("an account gone: %d %s", w.Code, w.Body)
	}
}

func TestAdminCreateRefusesWhatCannotBeWritten(t *testing.T) {
	p := newAdminAPI(t)
	newAccount(t, p.pool, "rui", "developer")
	developer := roleID(t, p.pool, "developer")
	base := func(username, email string, role any) gin.H {
		return gin.H{"username": username, "email": email, "display_name": "X", "password": "secret-1", "role_id": role, "is_active": true}
	}
	for _, c := range []struct {
		name string
		body gin.H
		code int
		want string
	}{
		{"username in use", base("rui", "x@example.com", developer), http.StatusConflict, `"USERNAME_TAKEN"`},
		{"email in use", base("x", "rui@example.com", developer), http.StatusConflict, `"EMAIL_TAKEN"`},
		{"role gone", base("y", "y@example.com", uuid.New()), http.StatusBadRequest, "role"},
	} {
		w := p.do("POST", "/api/users", c.body)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s: %d %s, want %d %s", c.name, w.Code, w.Body, c.code, c.want)
		}
		if body := strings.ToLower(w.Body.String()); strings.Contains(body, "sqlstate") || strings.Contains(body, "constraint") {
			t.Errorf("%s: the answer tells the failure: %s", c.name, w.Body)
		}
	}
	if w := p.do("POST", "/api/users", base("new", "new@example.com", developer)); w.Code != http.StatusCreated {
		t.Fatalf("creating: %d %s", w.Code, w.Body)
	}
}

// A deactivation takes the account's portal consumers away; an edit of
// an active account does not.
func TestAdminDeactivationRetiresThePortalConsumers(t *testing.T) {
	p := newAdminAPI(t)
	ana := newAccount(t, p.pool, "ana", "developer")
	if w := p.do("PUT", "/api/users/"+ana.String(), gin.H{"display_name": "Ana Lima"}); w.Code != http.StatusOK {
		t.Fatalf("editing: %d %s", w.Code, w.Body)
	}
	if got := p.retiredOnes(); len(got) != 0 {
		t.Fatalf("an edit of an active account retired %v", got)
	}
	if w := p.do("PUT", "/api/users/"+ana.String(), gin.H{"is_active": false}); w.Code != http.StatusOK {
		t.Fatalf("deactivating: %d %s", w.Code, w.Body)
	}
	if got := p.retiredOnes(); len(got) != 1 || got[0] != ana {
		t.Fatalf("after deactivating, retired %v", got)
	}
	// deactivated meanwhile, by another administrator: retired as well
	rui := newAccount(t, p.pool, "rui", "developer")
	w := whileHeld(t, p.pool, rui, `is_active = FALSE`, func() *httptest.ResponseRecorder {
		return p.do("PUT", "/api/users/"+rui.String(), gin.H{"display_name": "Rui"})
	})
	if w.Code != http.StatusOK {
		t.Fatalf("editing: %d %s", w.Code, w.Body)
	}
	if got := p.retiredOnes(); len(got) != 2 || got[1] != rui {
		t.Fatalf("after a deactivation meanwhile, retired %v", got)
	}
}

// An edit, even of the role, leaves the sessions alone.
func TestAdminEditKeepsTheSessions(t *testing.T) {
	p := newAdminAPI(t)
	ana := newAccount(t, p.pool, "ana", "developer")
	p.session(ana)
	if w := p.do("PUT", "/api/users/"+ana.String(), gin.H{"display_name": "Ana Lima", "role_id": roleID(t, p.pool, "admin")}); w.Code != http.StatusOK {
		t.Fatalf("editing: %d %s", w.Code, w.Body)
	}
	if n := p.liveSessions(ana); n != 1 {
		t.Fatalf("live sessions after an edit: %d", n)
	}
}

func TestAdminPasswordResetEndsTheSessions(t *testing.T) {
	p := newAdminAPI(t)
	ana := newAccount(t, p.pool, "ana", "developer")
	p.session(ana)
	if w := p.do("POST", "/api/users/"+ana.String()+"/reset-password", gin.H{"new_password": "reset-secret-1"}); w.Code != http.StatusOK {
		t.Fatalf("resetting: %d %s", w.Code, w.Body)
	}
	got := readAccount(t, p.pool, ana)
	if bcrypt.CompareHashAndPassword([]byte(got.Hash), []byte("reset-secret-1")) != nil || p.liveSessions(ana) != 0 {
		t.Fatalf("after the reset: live sessions %d", p.liveSessions(ana))
	}
}

// The reset and the end of the sessions go together.
func TestAdminPasswordResetIsAtomic(t *testing.T) {
	p := newAdminAPI(t)
	ana := newAccount(t, p.pool, "ana", "developer")
	p.session(ana)
	p.failWrites("refresh_tokens")
	p.generic(p.do("POST", "/api/users/"+ana.String()+"/reset-password", gin.H{"new_password": "reset-secret-1"}), "sessions not ended")
	if got := readAccount(t, p.pool, ana); got.Hash != "hash-1" || p.liveSessions(ana) != 1 {
		t.Fatalf("password %q, live sessions %d", got.Hash, p.liveSessions(ana))
	}
}

func TestAdminPasswordResetOfAnAccountGoneIsNotFound(t *testing.T) {
	p := newAdminAPI(t)
	if w := p.do("POST", "/api/users/"+uuid.New().String()+"/reset-password", gin.H{"new_password": "reset-secret-1"}); w.Code != http.StatusNotFound {
		t.Fatalf("an account gone: %d %s", w.Code, w.Body)
	}
}

// Internal failures are answered in general terms, their detail logged.
func TestAdminFailuresTellNoDetail(t *testing.T) {
	t.Run("reads", func(t *testing.T) {
		p := newAdminAPI(t)
		ana := newAccount(t, p.pool, "ana", "developer")
		p.exec(`ALTER TABLE users RENAME COLUMN avatar_url TO avatar_moved`)
		for _, c := range []struct{ method, path string }{
			{"GET", "/api/users"},
			{"GET", "/api/users/" + ana.String()},
			{"DELETE", "/api/users/" + ana.String()},
		} {
			p.generic(p.do(c.method, c.path, nil), c.method+" "+c.path)
		}
	})
	t.Run("writes", func(t *testing.T) {
		p := newAdminAPI(t)
		ana := newAccount(t, p.pool, "ana", "developer")
		before := readAccount(t, p.pool, ana)
		p.failWrites("users")
		p.generic(p.do("PUT", "/api/users/"+ana.String(), gin.H{"display_name": "Ana Lima"}), "edit")
		p.generic(p.do("POST", "/api/users/"+ana.String()+"/reset-password", gin.H{"new_password": "reset-secret-1"}), "reset")
		if got := readAccount(t, p.pool, ana); got != before {
			t.Fatalf("a failed write changed the account: %+v", got)
		}
	})
}

// Empty partial edits, including a misspelled field, must not report a
// successful update, touch updated_at or schedule portal cleanup.
func TestAdminEditRequiresAnEditableField(t *testing.T) {
	p := newAdminAPI(t)
	id := newAccount(t, p.pool, "ana", "developer")
	p.exec("UPDATE users SET is_active = false WHERE id = $1", id)
	updated := func() time.Time {
		t.Helper()
		var ts time.Time
		if err := p.pool.QueryRow(context.Background(), "SELECT updated_at FROM users WHERE id = $1", id).Scan(&ts); err != nil {
			t.Fatal(err)
		}
		return ts
	}
	before := updated()
	for _, tc := range []struct {
		name string
		body gin.H
	}{
		{"empty", gin.H{}},
		{"unknown", gin.H{"active": true}},
		{"null only", gin.H{"is_active": nil}},
	} {
		w := p.do("PUT", "/api/users/"+id.String(), tc.body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", tc.name, w.Code)
		}
	}
	if !updated().Equal(before) || len(p.retiredOnes()) != 0 {
		t.Errorf("empty edits changed timestamp: %v, cleanup calls: %d", !updated().Equal(before), len(p.retiredOnes()))
	}
}
