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
	"github.com/pquerna/otp/totp"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/crypto/bcrypt"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// securityAPI serves the password change and the TOTP routes over a real
// database, as the user in the X-Test-User header.
type securityAPI struct {
	t    *testing.T
	pool *pgxpool.Pool
	r    *gin.Engine
	logs *observer.ObservedLogs
}

func newSecurityAPI(t *testing.T) *securityAPI {
	t.Helper()
	pool, _ := testdb.Pool(t)
	core, logs := observer.New(zap.DebugLevel)
	h := NewProfileHandler(repository.NewUserRepository(pool),
		middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop()), zap.New(core))
	gin.SetMode(gin.TestMode)
	r := gin.New()
	as := func(c *gin.Context) {
		if id, err := uuid.Parse(c.GetHeader("X-Test-User")); err == nil {
			c.Set(string(middleware.UserIDKey), id)
		}
	}
	r.POST("/api/auth/profile/password", as, h.ChangePassword)
	r.POST("/api/auth/totp/setup", as, h.TOTPSetup)
	r.POST("/api/auth/totp/enable", as, h.TOTPEnable)
	r.POST("/api/auth/totp/disable", as, h.TOTPDisable)
	return &securityAPI{t: t, pool: pool, r: r, logs: logs}
}

func (p *securityAPI) post(user uuid.UUID, path string, body any) *httptest.ResponseRecorder {
	p.t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-User", user.String())
	w := httptest.NewRecorder()
	p.r.ServeHTTP(w, req)
	return w
}

func (p *securityAPI) exec(sql string, args ...any) {
	p.t.Helper()
	if _, err := p.pool.Exec(context.Background(), sql, args...); err != nil {
		p.t.Fatal(err)
	}
}

const (
	oldPassword = "old-secret-1"
	newPassword = "new-secret-2"
)

// user is an account whose password is oldPassword, with one live session
// and, when secret is set, TOTP on it (enabled as told).
func (p *securityAPI) user(secret string, enabled bool) uuid.UUID {
	p.t.Helper()
	id := newAccount(p.t, p.pool, "ana", "developer")
	hash, err := bcrypt.GenerateFromPassword([]byte(oldPassword), bcrypt.MinCost)
	if err != nil {
		p.t.Fatal(err)
	}
	p.exec(`UPDATE users SET password_hash = $2, totp_secret = $3, totp_enabled = $4 WHERE id = $1`, id, string(hash), secret, enabled)
	p.exec(`INSERT INTO refresh_tokens (user_id, token_hash, expires_at) VALUES ($1, 'session-1', NOW() + interval '1 day')`, id)
	return id
}

func (p *securityAPI) liveSessions(id uuid.UUID) int {
	p.t.Helper()
	var n int
	if err := p.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1 AND revoked_at IS NULL`, id).Scan(&n); err != nil {
		p.t.Fatal(err)
	}
	return n
}

func (p *securityAPI) passwordIs(id uuid.UUID, password string) bool {
	p.t.Helper()
	return bcrypt.CompareHashAndPassword([]byte(readAccount(p.t, p.pool, id).Hash), []byte(password)) == nil
}

// failWrites makes every write to table fail, as a failure of the database
// would, with a message that must not reach the answer.
func (p *securityAPI) failWrites(table string) {
	p.t.Helper()
	p.exec(`CREATE FUNCTION synthetic_failure() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'synthetic storage failure'; END $$`)
	p.exec(`CREATE TRIGGER synthetic_failure BEFORE UPDATE ON ` + table + ` FOR EACH STATEMENT EXECUTE FUNCTION synthetic_failure()`)
}

// generic: a 500 that tells nothing of the failure, logged with its detail.
func (p *securityAPI) generic(w *httptest.ResponseRecorder, what string) {
	p.t.Helper()
	if w.Code != http.StatusInternalServerError {
		p.t.Fatalf("%s: %d %s, want 500", what, w.Code, w.Body)
	}
	if body := strings.ToLower(w.Body.String()); strings.Contains(body, "synthetic") || strings.Contains(body, "sqlstate") ||
		strings.Contains(body, "column") {
		p.t.Fatalf("%s: the answer tells the failure: %s", what, w.Body)
	}
	if p.logs.FilterFieldKey("error").Len() == 0 {
		p.t.Fatalf("%s: the failure was not logged", what)
	}
}

func code(t *testing.T, secret string) string {
	t.Helper()
	c, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const testSecret = "JBSWY3DPEHPK3PXP"

func TestChangingThePasswordEndsTheSessions(t *testing.T) {
	p := newSecurityAPI(t)
	ana := p.user("", false)
	w := p.post(ana, "/api/auth/profile/password", gin.H{"current_password": oldPassword, "new_password": newPassword})
	if w.Code != http.StatusOK {
		t.Fatalf("changing: %d %s", w.Code, w.Body)
	}
	if !p.passwordIs(ana, newPassword) || p.liveSessions(ana) != 0 {
		t.Fatalf("new password %v, live sessions %d", p.passwordIs(ana, newPassword), p.liveSessions(ana))
	}
}

// The password and the end of the sessions go together: when the sessions
// cannot be ended, the password stays as it was.
func TestAPasswordIsNotChangedWhenTheSessionsCannotBeEnded(t *testing.T) {
	p := newSecurityAPI(t)
	ana := p.user("", false)
	p.failWrites("refresh_tokens")
	w := p.post(ana, "/api/auth/profile/password", gin.H{"current_password": oldPassword, "new_password": newPassword})
	p.generic(w, "sessions not ended")
	if !p.passwordIs(ana, oldPassword) || p.liveSessions(ana) != 1 {
		t.Fatalf("old password %v, live sessions %d", p.passwordIs(ana, oldPassword), p.liveSessions(ana))
	}
}

// A password changed meanwhile is not overwritten with one verified
// against the password before.
func TestAPasswordChangedMeanwhileIsKept(t *testing.T) {
	p := newSecurityAPI(t)
	ana := p.user("", false)
	w := concurrently(t, p.pool, ana, roleID(t, p.pool, "developer"), func() *httptest.ResponseRecorder {
		return p.post(ana, "/api/auth/profile/password", gin.H{"current_password": oldPassword, "new_password": newPassword})
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("a password changed meanwhile: %d %s, want 409", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, ana).Hash; got != "hash-2" || p.liveSessions(ana) != 1 {
		t.Fatalf("password %q, live sessions %d", got, p.liveSessions(ana))
	}
}

// Setting up TOTP while it was enabled meanwhile keeps the enabled one.
func TestTOTPSetupKeepsOneEnabledMeanwhile(t *testing.T) {
	p := newSecurityAPI(t)
	ana := p.user("", false)
	w := concurrently(t, p.pool, ana, roleID(t, p.pool, "developer"), func() *httptest.ResponseRecorder {
		return p.post(ana, "/api/auth/totp/setup", nil)
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("a setup over an enabled TOTP: %d %s, want 400", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, ana); got.TOTPSecret != "totp-2" || !got.TOTP {
		t.Fatalf("after the setup: %+v", got)
	}
}

// Enabling TOTP with the code of a secret replaced meanwhile writes
// nothing back.
func TestTOTPEnableKeepsASecretReplacedMeanwhile(t *testing.T) {
	p := newSecurityAPI(t)
	ana := p.user(testSecret, false)
	w := concurrently(t, p.pool, ana, roleID(t, p.pool, "developer"), func() *httptest.ResponseRecorder {
		return p.post(ana, "/api/auth/totp/enable", gin.H{"code": code(t, testSecret)})
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("enabling a secret replaced meanwhile: %d %s, want 409", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, ana); got.TOTPSecret != "totp-2" || !got.TOTP {
		t.Fatalf("after enabling: %+v", got)
	}
}

// Disabling TOTP with a password changed meanwhile disables nothing.
func TestTOTPDisableNeedsThePasswordAsItIs(t *testing.T) {
	p := newSecurityAPI(t)
	ana := p.user(testSecret, true)
	w := concurrently(t, p.pool, ana, roleID(t, p.pool, "developer"), func() *httptest.ResponseRecorder {
		return p.post(ana, "/api/auth/totp/disable", gin.H{"password": oldPassword})
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("disabling with a password changed meanwhile: %d %s, want 409", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, ana); got.TOTPSecret != "totp-2" || !got.TOTP {
		t.Fatalf("after disabling: %+v", got)
	}
}

func TestTOTPSetupEnableAndDisable(t *testing.T) {
	p := newSecurityAPI(t)
	ana := p.user("", false)
	w := p.post(ana, "/api/auth/totp/setup", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("setup: %d %s", w.Code, w.Body)
	}
	secret := decode[struct {
		Secret string `json:"secret"`
	}](t, w).Secret
	if w := p.post(ana, "/api/auth/totp/enable", gin.H{"code": code(t, secret)}); w.Code != http.StatusOK {
		t.Fatalf("enable: %d %s", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, ana); got.TOTPSecret != secret || !got.TOTP {
		t.Fatalf("enabled: %+v", got)
	}
	if w := p.post(ana, "/api/auth/totp/disable", gin.H{"password": oldPassword}); w.Code != http.StatusOK {
		t.Fatalf("disable: %d %s", w.Code, w.Body)
	}
	if got := readAccount(t, p.pool, ana); got.TOTPSecret != "" || got.TOTP {
		t.Fatalf("disabled: %+v", got)
	}
}

// A write that fails is answered in general terms, and logged.
func TestPasswordAndTOTPWriteFailuresTellNoDetail(t *testing.T) {
	for _, c := range []struct {
		name, path string
		secret     string
		enabled    bool
		body       func(t *testing.T) any
	}{
		{"password", "/api/auth/profile/password", "", false, func(*testing.T) any {
			return gin.H{"current_password": oldPassword, "new_password": newPassword}
		}},
		{"setup", "/api/auth/totp/setup", "", false, func(*testing.T) any { return nil }},
		{"enable", "/api/auth/totp/enable", testSecret, false, func(t *testing.T) any { return gin.H{"code": code(t, testSecret)} }},
		{"disable", "/api/auth/totp/disable", testSecret, true, func(*testing.T) any { return gin.H{"password": oldPassword} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newSecurityAPI(t)
			ana := p.user(c.secret, c.enabled)
			before := readAccount(t, p.pool, ana)
			p.failWrites("users")
			p.generic(p.post(ana, c.path, c.body(t)), c.name)
			if got := readAccount(t, p.pool, ana); got != before {
				t.Fatalf("a failed write changed the account: %+v", got)
			}
		})
	}
}

// An account that cannot be read is an internal failure, not one gone.
func TestPasswordAndTOTPReadFailuresAreNotNotFound(t *testing.T) {
	for _, c := range []struct{ name, path string }{
		{"password", "/api/auth/profile/password"},
		{"setup", "/api/auth/totp/setup"},
		{"enable", "/api/auth/totp/enable"},
		{"disable", "/api/auth/totp/disable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newSecurityAPI(t)
			ana := p.user(testSecret, false)
			p.exec(`ALTER TABLE users RENAME COLUMN avatar_url TO avatar_moved`)
			body := gin.H{"current_password": oldPassword, "new_password": newPassword, "code": "123456", "password": oldPassword}
			p.generic(p.post(ana, c.path, body), c.name)
		})
	}
}

func TestPasswordAndTOTPOfAnAccountGoneAreNotFound(t *testing.T) {
	p := newSecurityAPI(t)
	body := gin.H{"current_password": oldPassword, "new_password": newPassword, "code": "123456", "password": oldPassword}
	for _, path := range []string{"/api/auth/profile/password", "/api/auth/totp/setup", "/api/auth/totp/enable", "/api/auth/totp/disable"} {
		if w := p.post(uuid.New(), path, body); w.Code != http.StatusNotFound {
			t.Errorf("%s of an account gone: %d %s", path, w.Code, w.Body)
		}
	}
}
