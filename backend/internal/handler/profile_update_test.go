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
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// profileAPI serves PUT /api/auth/profile over a real database, as the
// user in the X-Test-User header.
type profileAPI struct {
	t    *testing.T
	pool *pgxpool.Pool
	r    *gin.Engine
	logs *observer.ObservedLogs
}

func newProfileAPI(t *testing.T) *profileAPI {
	t.Helper()
	pool, _ := testdb.Pool(t)
	core, logs := observer.New(zap.DebugLevel)
	log := zap.New(core)
	h := NewProfileHandler(repository.NewUserRepository(pool),
		middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop()), log)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.PUT("/api/auth/profile", func(c *gin.Context) {
		if id, err := uuid.Parse(c.GetHeader("X-Test-User")); err == nil {
			c.Set(string(middleware.UserIDKey), id)
		}
	}, h.UpdateProfile)
	return &profileAPI{t: t, pool: pool, r: r, logs: logs}
}

func (p *profileAPI) put(user uuid.UUID, body any) *httptest.ResponseRecorder {
	p.t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest("PUT", "/api/auth/profile", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-User", user.String())
	w := httptest.NewRecorder()
	p.r.ServeHTTP(w, req)
	return w
}

// account is what a profile edit must not touch, and what it may.
type account struct {
	// Email is "<none>" when there is none.
	Username, Name, Avatar, Hash, TOTPSecret, Email string
	Role                                            uuid.UUID
	Active, TOTP                                    bool
}

func readAccount(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) account {
	t.Helper()
	var a account
	if err := pool.QueryRow(context.Background(), `SELECT username, display_name, avatar_url, COALESCE(password_hash, ''),
		totp_secret, COALESCE(email, '<none>'), role_id, is_active, totp_enabled FROM users WHERE id = $1`, id).
		Scan(&a.Username, &a.Name, &a.Avatar, &a.Hash, &a.TOTPSecret, &a.Email, &a.Role, &a.Active, &a.TOTP); err != nil {
		t.Fatal(err)
	}
	return a
}

func newAccount(t *testing.T, pool *pgxpool.Pool, name, role string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(context.Background(), `INSERT INTO users (username, email, display_name, password_hash, role_id, avatar_url)
		SELECT $1::text, $1::text || '@example.com', $1::text, 'hash-1', id, 'https://img.example/' || $1::text FROM roles WHERE name = $2
		RETURNING id`, name, role).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func roleID(t *testing.T, pool *pgxpool.Pool, name string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(context.Background(), `SELECT id FROM roles WHERE name = $1`, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// concurrently holds the user's row with a change of its role, state,
// password and TOTP, runs edit while it is held, and commits once edit
// waits for the row: an edit that read the account before writing it
// would write the old values back.
func concurrently(t *testing.T, pool *pgxpool.Pool, user uuid.UUID, role uuid.UUID, edit func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE users SET role_id = $2, is_active = FALSE, password_hash = 'hash-2',
		totp_secret = 'totp-2', totp_enabled = TRUE WHERE id = $1`, user, role); err != nil {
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

func TestProfileEditKeepsConcurrentAccountChanges(t *testing.T) {
	p := newProfileAPI(t)
	ana := newAccount(t, p.pool, "ana", "developer")
	admin := roleID(t, p.pool, "admin")
	w := concurrently(t, p.pool, ana, admin, func() *httptest.ResponseRecorder {
		return p.put(ana, gin.H{"display_name": "Ana Lima", "email": "ana.lima@example.com"})
	})
	if w.Code != http.StatusOK {
		t.Fatalf("editing: %d %s", w.Code, w.Body)
	}
	got := readAccount(t, p.pool, ana)
	if got.Name != "Ana Lima" || got.Email != "ana.lima@example.com" {
		t.Fatalf("the edit was lost: %+v", got)
	}
	if got.Role != admin || got.Active || got.Hash != "hash-2" || got.TOTPSecret != "totp-2" || !got.TOTP {
		t.Fatalf("a concurrent change was undone: %+v", got)
	}
	if body := w.Body.String(); strings.Contains(body, "hash-2") || strings.Contains(body, "totp-2") {
		t.Fatalf("the answer holds a secret: %s", body)
	}
}

// Only the display name, the email and the avatar are the user's to
// edit; the avatar only when sent. An absent email clears it, as before.
func TestProfileEditTouchesTheOwnFieldsAlone(t *testing.T) {
	p := newProfileAPI(t)
	ana := newAccount(t, p.pool, "ana", "developer")
	before := readAccount(t, p.pool, ana)
	w := p.put(ana, gin.H{"display_name": "Ana", "email": "a@example.com", "username": "root",
		"role_id": roleID(t, p.pool, "admin"), "is_active": false, "password_hash": "x", "totp_enabled": true})
	if w.Code != http.StatusOK {
		t.Fatalf("editing: %d %s", w.Code, w.Body)
	}
	got := readAccount(t, p.pool, ana)
	want := before
	want.Name, want.Email = "Ana", "a@example.com"
	if got != want {
		t.Fatalf("after editing: %+v, want %+v", got, want)
	}
	if w := p.put(ana, gin.H{"display_name": "Ana", "avatar_url": "https://img.example/new"}); w.Code != http.StatusOK {
		t.Fatalf("editing the avatar: %d %s", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, ana); got.Avatar != "https://img.example/new" || got.Email != "<none>" {
		t.Fatalf("after editing the avatar: %+v", got)
	}
	if w := p.put(ana, gin.H{"email": "b@example.com"}); w.Code != http.StatusBadRequest {
		t.Fatalf("without a display name: %d %s", w.Code, w.Body)
	}
}

func TestProfileEditRefusesAnEmailInUse(t *testing.T) {
	p := newProfileAPI(t)
	ana := newAccount(t, p.pool, "ana", "developer")
	newAccount(t, p.pool, "rui", "developer")
	before := readAccount(t, p.pool, ana)
	w := p.put(ana, gin.H{"display_name": "Ana", "email": "rui@example.com"})
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"EMAIL_TAKEN"`) {
		t.Fatalf("an email in use: %d %s", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, ana); got != before {
		t.Fatalf("a refused edit changed the account: %+v", got)
	}
}

// failUserWrites makes every update of users fail, with a message that
// must not reach the answer.
func failUserWrites(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	for _, sql := range []string{
		`CREATE FUNCTION synthetic_failure() RETURNS trigger LANGUAGE plpgsql AS
			$$ BEGIN RAISE EXCEPTION 'synthetic storage failure'; END $$`,
		`CREATE TRIGGER synthetic_failure BEFORE UPDATE ON users FOR EACH STATEMENT EXECUTE FUNCTION synthetic_failure()`,
	} {
		if _, err := pool.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
}

// An internal failure is answered in general terms; its detail is logged.
func TestProfileEditFailureTellsNoDetail(t *testing.T) {
	p := newProfileAPI(t)
	ana := newAccount(t, p.pool, "ana", "developer")
	failUserWrites(t, p.pool)
	w := p.put(ana, gin.H{"display_name": "Ana Lima"})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("a failed write: %d %s", w.Code, w.Body)
	}
	if body := strings.ToLower(w.Body.String()); strings.Contains(body, "synthetic") || strings.Contains(body, "sqlstate") {
		t.Fatalf("the answer tells the failure: %s", w.Body)
	}
	if p.logs.FilterMessageSnippet("profile").FilterFieldKey("error").Len() == 0 {
		t.Fatal("the failure was not logged")
	}
}

func TestProfileEditOfAnAccountGoneIsNotFound(t *testing.T) {
	p := newProfileAPI(t)
	if w := p.put(uuid.New(), gin.H{"display_name": "Nobody"}); w.Code != http.StatusNotFound {
		t.Fatalf("an account gone: %d %s", w.Code, w.Body)
	}
}

// The portal's own edit keeps concurrent changes too, refuses an email
// in use with 409, and logs a failure it answers in general terms.
func TestPortalProfileEditKeepsConcurrentAccountChanges(t *testing.T) {
	p := newPortalRoutes(t)
	admin := roleID(t, p.pool, "admin")
	w := concurrently(t, p.pool, p.ana, admin, func() *httptest.ResponseRecorder {
		return p.call(p.token(p.ana, "portal:read"), "PUT", "/api/portal/my/profile",
			gin.H{"display_name": "Ana Lima", "email": "ana.lima@example.com"})
	})
	if w.Code != http.StatusOK {
		t.Fatalf("editing: %d %s", w.Code, w.Body)
	}
	got := readAccount(t, p.pool, p.ana)
	if got.Name != "Ana Lima" || got.Role != admin || got.Active || got.Hash != "hash-2" || !got.TOTP {
		t.Fatalf("after editing: %+v", got)
	}
}

func TestPortalProfileEditRefusesAnEmailInUse(t *testing.T) {
	p := newPortalRoutes(t)
	before := readAccount(t, p.pool, p.ana)
	w := p.call(p.token(p.ana, "portal:read"), "PUT", "/api/portal/my/profile",
		gin.H{"display_name": "Ana", "email": "rui@example.com"})
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"EMAIL_TAKEN"`) {
		t.Fatalf("an email in use: %d %s", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, p.ana); got != before {
		t.Fatalf("a refused edit changed the account: %+v", got)
	}
}

func TestPortalProfileEditFailureIsLogged(t *testing.T) {
	p := newPortalRoutes(t)
	core, logs := observer.New(zap.DebugLevel)
	p.h.logger = zap.New(core)
	failUserWrites(t, p.pool)
	w := p.call(p.token(p.ana, "portal:read"), "PUT", "/api/portal/my/profile",
		gin.H{"display_name": "Ana Lima"})
	if w.Code != http.StatusInternalServerError || strings.Contains(strings.ToLower(w.Body.String()), "synthetic") {
		t.Fatalf("a failed write: %d %s", w.Code, w.Body)
	}
	if logs.FilterMessageSnippet("profile").FilterFieldKey("error").Len() == 0 {
		t.Fatal("the failure was not logged")
	}
}
