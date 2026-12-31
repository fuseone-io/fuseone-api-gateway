// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

const tokenTestSecret = "api-token-test-secret-0123456789abcdef"

// tokenAPI serves the API token routes and a few probes behind the admin
// API's authentication, over a real database.
type tokenAPI struct {
	t    *testing.T
	pool *pgxpool.Pool
	r    *gin.Engine
}

func newTokenAPI(t *testing.T) *tokenAPI {
	t.Helper()
	pool, _ := testdb.Pool(t)
	p := &tokenAPI{t: t, pool: pool}
	tokens := repository.NewAPITokenRepository(pool)
	auditor := middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop())
	h := NewAPITokenHandler(tokens, auditor, zap.NewNop())

	gin.SetMode(gin.TestMode)
	r := gin.New()
	api := r.Group("/api", middleware.RequireAuthOrToken(tokenTestSecret, tokens, zap.NewNop()))
	probe := func(c *gin.Context) {
		id, _ := middleware.GetUserID(c)
		token, _ := middleware.GetAPITokenID(c)
		c.JSON(http.StatusOK, gin.H{"user": id, "token": token, "permissions": middleware.GetPermissions(c)})
	}
	api.GET("/probe/users", middleware.RequirePermission("users:read"), probe)
	api.GET("/probe/routes", middleware.RequirePermission("routes:write"), probe)
	api.POST("/probe/audit", middleware.RequirePermission("routes:write"), func(c *gin.Context) {
		id := "r1"
		auditor.LogSuccess(c, "update", "route", &id, `{"probe":true}`)
		c.JSON(http.StatusOK, gin.H{})
	})
	api.PUT("/auth/profile", middleware.RequireSession(), probe)
	api.GET("/auth/me", NewAuthHandler(nil, repository.NewUserRepository(pool), auditor, zap.NewNop()).Me)
	RegisterAPITokenRoutes(api, h)
	p.r = r
	return p
}

func (p *tokenAPI) exec(sql string, args ...any) {
	p.t.Helper()
	if _, err := p.pool.Exec(context.Background(), sql, args...); err != nil {
		p.t.Fatal(err)
	}
}

// user creates an active user with a role of its own holding perms.
func (p *tokenAPI) user(name string, perms ...string) uuid.UUID {
	p.t.Helper()
	raw, _ := json.Marshal(perms)
	var id uuid.UUID
	err := p.pool.QueryRow(context.Background(), `WITH r AS (
			INSERT INTO roles (name, permissions) VALUES ($1, $2) RETURNING id)
		INSERT INTO users (username, display_name, role_id) SELECT $1, $1, id FROM r RETURNING id`,
		name, raw).Scan(&id)
	if err != nil {
		p.t.Fatal(err)
	}
	return id
}

// session is a console session of user with perms, as the login issues it.
func (p *tokenAPI) session(user uuid.UUID, name string, perms ...string) string {
	p.t.Helper()
	claims := middleware.JWTClaims{UserID: user, Username: name, Role: name, Permissions: perms,
		RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}}
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(tokenTestSecret))
	if err != nil {
		p.t.Fatal(err)
	}
	return s
}

func (p *tokenAPI) do(method, path, bearer string, body any) *httptest.ResponseRecorder {
	p.t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.RemoteAddr = "198.51.100.7:4321"
	w := httptest.NewRecorder()
	p.r.ServeHTTP(w, req)
	return w
}

type tokenAnswer struct {
	ID          uuid.UUID  `json:"id"`
	Name        string     `json:"name"`
	OwnerID     uuid.UUID  `json:"owner_id"`
	Prefix      string     `json:"prefix"`
	Permissions []string   `json:"permissions"`
	ExpiresAt   time.Time  `json:"expires_at"`
	LastUsedAt  *time.Time `json:"last_used_at"`
	RevokedAt   *time.Time `json:"revoked_at"`
	Status      string     `json:"status"`
	Token       string     `json:"token"`
}

func tokenData[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var body struct{ Data T }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: %v", w.Body, err)
	}
	return body.Data
}

func request(perms []string, days int) map[string]any {
	return map[string]any{"name": "terraform", "description": "infra pipeline", "permissions": perms,
		"expires_at": time.Now().Add(time.Duration(days) * 24 * time.Hour).UTC().Format(time.RFC3339)}
}

// issue creates a token for the session's own user.
func (p *tokenAPI) issue(session string, perms ...string) tokenAnswer {
	p.t.Helper()
	w := p.do("POST", "/api/api-tokens", session, request(perms, 30))
	if w.Code != http.StatusCreated {
		p.t.Fatalf("creating a token: %d %s", w.Code, w.Body)
	}
	return tokenData[tokenAnswer](p.t, w)
}

func (p *tokenAPI) tokenCount() int {
	p.t.Helper()
	var n int
	if err := p.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM api_tokens`).Scan(&n); err != nil {
		p.t.Fatal(err)
	}
	return n
}

func TestAPITokenIsShownOnceAndStoredHashed(t *testing.T) {
	p := newTokenAPI(t)
	ana := p.user("ana", "routes:read", "routes:write")
	w := p.do("POST", "/api/api-tokens", p.session(ana, "ana", "routes:read", "routes:write"), request([]string{"routes:read"}, 30))
	if w.Code != http.StatusCreated {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control %q, want no-store", got)
	}
	tok := tokenData[tokenAnswer](t, w)
	if !strings.HasPrefix(tok.Token, "fogw_") || len(tok.Token) < 40 {
		t.Fatalf("token %q", tok.Token)
	}
	if tok.OwnerID != ana || tok.Status != "active" || !strings.HasPrefix(tok.Token, tok.Prefix) || len(tok.Prefix) >= len(tok.Token)/2 {
		t.Fatalf("answer %+v", tok)
	}
	sum := sha256.Sum256([]byte(tok.Token))
	var stored, hashed int
	if err := p.pool.QueryRow(context.Background(), `SELECT
			COUNT(*) FILTER (WHERE position($1 in row_to_json(t)::text) > 0),
			COUNT(*) FILTER (WHERE token_hash = $2)
		FROM api_tokens t`, tok.Token, hex.EncodeToString(sum[:])).Scan(&stored, &hashed); err != nil {
		t.Fatal(err)
	}
	if stored != 0 || hashed != 1 {
		t.Fatalf("token stored in clear: %d, by its hash: %d", stored, hashed)
	}
	for _, path := range []string{"/api/api-tokens", "/api/api-tokens/" + tok.ID.String()} {
		w := p.do("GET", path, p.session(ana, "ana", "routes:read"), nil)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), tok.Token) || strings.Contains(w.Body.String(), `"token"`) {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}

func TestAPITokenActsWithTheIntersectionOfItsAndTheOwnersPermissions(t *testing.T) {
	p := newTokenAPI(t)
	ana := p.user("ana", "users:read", "routes:write")
	tok := p.issue(p.session(ana, "ana", "users:read", "routes:write"), "users:read")

	w := p.do("GET", "/api/probe/users", tok.Token, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("token with users:read: %d %s", w.Code, w.Body)
	}
	var probe struct {
		User        uuid.UUID
		Token       uuid.UUID
		Permissions []string
	}
	_ = json.Unmarshal(w.Body.Bytes(), &probe)
	if probe.User != ana || probe.Token != tok.ID || fmt.Sprint(probe.Permissions) != "[users:read]" {
		t.Fatalf("identity %+v", probe)
	}
	// The owner holds routes:write; the token was not given it.
	if w := p.do("GET", "/api/probe/routes", tok.Token, nil); w.Code != http.StatusForbidden {
		t.Fatalf("permission outside the token: %d", w.Code)
	}
	// Narrowing the owner's role takes effect at once.
	p.exec(`UPDATE roles SET permissions = '["routes:write"]' WHERE name = 'ana'`)
	if w := p.do("GET", "/api/probe/users", tok.Token, nil); w.Code != http.StatusForbidden {
		t.Fatalf("after the role lost users:read: %d", w.Code)
	}
}

func TestAPITokenWithWildcardFollowsTheOwnersRole(t *testing.T) {
	p := newTokenAPI(t)
	admin := p.user("ops-admin", "*")
	tok := p.issue(p.session(admin, "ops-admin", "*"), "*")
	if w := p.do("GET", "/api/probe/routes", tok.Token, nil); w.Code != http.StatusOK {
		t.Fatalf("wildcard token of a wildcard owner: %d", w.Code)
	}
	p.exec(`UPDATE roles SET permissions = '["users:read"]' WHERE name = 'ops-admin'`)
	if w := p.do("GET", "/api/probe/routes", tok.Token, nil); w.Code != http.StatusForbidden {
		t.Fatalf("wildcard token after the role narrowed: %d", w.Code)
	}
	if w := p.do("GET", "/api/probe/users", tok.Token, nil); w.Code != http.StatusOK {
		t.Fatalf("wildcard token keeps what the role still grants: %d", w.Code)
	}
}

func TestAPITokenRefusalsLookAlike(t *testing.T) {
	p := newTokenAPI(t)
	ana := p.user("ana", "users:read")
	s := p.session(ana, "ana", "users:read")
	revoked, expired := p.issue(s, "users:read"), p.issue(s, "users:read")
	if w := p.do("DELETE", "/api/api-tokens/"+revoked.ID.String(), s, nil); w.Code != http.StatusOK {
		t.Fatalf("revoking: %d %s", w.Code, w.Body)
	}
	p.exec(`UPDATE api_tokens SET expires_at = NOW() - interval '1 second' WHERE id = $1`, expired.ID)

	bruno := p.user("bruno", "users:read")
	disabled := p.issue(p.session(bruno, "bruno", "users:read"), "users:read")
	p.exec(`UPDATE users SET is_active = false WHERE id = $1`, bruno)

	var first string
	for name, token := range map[string]string{
		"revoked": revoked.Token, "expired": expired.Token, "inactive owner": disabled.Token,
		"unknown": "fogw_" + strings.Repeat("A", 43), "malformed": "fogw_",
	} {
		w := p.do("GET", "/api/probe/users", token, nil)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
		if first == "" {
			first = w.Body.String()
		} else if w.Body.String() != first {
			t.Fatalf("%s answers differently: %s vs %s", name, w.Body, first)
		}
	}
}

func TestAPITokenCannotGrantMoreThanItsCreatorAndOwnerHold(t *testing.T) {
	p := newTokenAPI(t)
	ana := p.user("ana", "routes:read")
	if w := p.do("POST", "/api/api-tokens", p.session(ana, "ana", "routes:read"), request([]string{"routes:write"}, 30)); w.Code != http.StatusForbidden {
		t.Fatalf("permission the creator lacks: %d %s", w.Code, w.Body)
	}
	if w := p.do("POST", "/api/api-tokens", p.session(ana, "ana", "routes:read"), request([]string{"*"}, 30)); w.Code != http.StatusForbidden {
		t.Fatalf("wildcard by a creator without it: %d %s", w.Code, w.Body)
	}

	robot := p.user("robot", "routes:read", "routes:write")
	other := request([]string{"routes:read"}, 30)
	other["owner_id"] = robot
	// Another user's token needs users:write.
	if w := p.do("POST", "/api/api-tokens", p.session(ana, "ana", "routes:read"), other); w.Code != http.StatusForbidden {
		t.Fatalf("token for another user without users:write: %d %s", w.Code, w.Body)
	}
	// An administrator issues it for the service account, within its role.
	admin := p.user("boss", "*")
	boss := p.session(admin, "boss", "*")
	w := p.do("POST", "/api/api-tokens", boss, other)
	if w.Code != http.StatusCreated || tokenData[tokenAnswer](t, w).OwnerID != robot {
		t.Fatalf("service account token: %d %s", w.Code, w.Body)
	}
	beyond := request([]string{"users:write"}, 30)
	beyond["owner_id"] = robot
	if w := p.do("POST", "/api/api-tokens", boss, beyond); w.Code != http.StatusForbidden {
		t.Fatalf("permission the owner's role lacks: %d %s", w.Code, w.Body)
	}
	if n := p.tokenCount(); n != 1 {
		t.Fatalf("%d tokens stored, want only the allowed one", n)
	}
}

func TestAPITokenRequestValidation(t *testing.T) {
	p := newTokenAPI(t)
	ana := p.user("ana", "routes:read", "users:write")
	s := p.session(ana, "ana", "routes:read", "users:write")
	ghost := request([]string{"routes:read"}, 30)
	ghost["owner_id"] = uuid.New()
	for name, body := range map[string]map[string]any{
		"no name":         {"name": "  ", "permissions": []string{"routes:read"}, "expires_at": time.Now().Add(time.Hour)},
		"long name":       {"name": strings.Repeat("é", 101), "permissions": []string{"routes:read"}, "expires_at": time.Now().Add(time.Hour)},
		"no permissions":  {"name": "x", "permissions": []string{}, "expires_at": time.Now().Add(time.Hour)},
		"bad permission":  {"name": "x", "permissions": []string{"routes read"}, "expires_at": time.Now().Add(time.Hour)},
		"no expiry":       {"name": "x", "permissions": []string{"routes:read"}},
		"past expiry":     {"name": "x", "permissions": []string{"routes:read"}, "expires_at": time.Now().Add(-time.Minute)},
		"too long expiry": request([]string{"routes:read"}, 367),
		"unknown owner":   ghost,
	} {
		if w := p.do("POST", "/api/api-tokens", s, body); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if n := p.tokenCount(); n != 0 {
		t.Fatalf("%d tokens stored by refused requests", n)
	}
}

func TestAPITokenCannotActAsASession(t *testing.T) {
	p := newTokenAPI(t)
	admin := p.user("boss", "*")
	tok := p.issue(p.session(admin, "boss", "*"), "*")
	if w := p.do("POST", "/api/api-tokens", tok.Token, request([]string{"routes:read"}, 30)); w.Code != http.StatusForbidden {
		t.Fatalf("a token minting a token: %d %s", w.Code, w.Body)
	}
	if w := p.do("PUT", "/api/auth/profile", tok.Token, map[string]any{}); w.Code != http.StatusForbidden {
		t.Fatalf("a token on the account routes: %d %s", w.Code, w.Body)
	}
	if w := p.do("PUT", "/api/auth/profile", p.session(admin, "boss", "*"), map[string]any{}); w.Code != http.StatusOK {
		t.Fatalf("a session on the account routes: %d %s", w.Code, w.Body)
	}
	if n := p.tokenCount(); n != 1 {
		t.Fatalf("%d tokens, want 1", n)
	}
}

func TestAPITokenRevocationAndVisibility(t *testing.T) {
	p := newTokenAPI(t)
	ana := p.user("ana", "routes:read")
	bruno := p.user("bruno", "routes:read")
	anaTok := p.issue(p.session(ana, "ana", "routes:read"), "routes:read")
	brunoSession := p.session(bruno, "bruno", "routes:read")

	// Someone else's token is not found without the user permissions.
	if w := p.do("GET", "/api/api-tokens/"+anaTok.ID.String(), brunoSession, nil); w.Code != http.StatusNotFound {
		t.Fatalf("reading another's token: %d", w.Code)
	}
	if w := p.do("DELETE", "/api/api-tokens/"+anaTok.ID.String(), brunoSession, nil); w.Code != http.StatusNotFound {
		t.Fatalf("revoking another's token: %d", w.Code)
	}
	if w := p.do("GET", "/api/api-tokens?owner_id="+ana.String(), brunoSession, nil); w.Code != http.StatusForbidden {
		t.Fatalf("listing another's tokens: %d", w.Code)
	}
	if w := p.do("GET", "/api/probe/users", anaTok.Token, nil); w.Code != http.StatusForbidden {
		t.Fatalf("token still answers: %d", w.Code) // authenticated, lacks users:read
	}

	// An auditor with users:read sees them; only users:write revokes them.
	auditor := p.session(bruno, "bruno", "users:read")
	w := p.do("GET", "/api/api-tokens?owner_id="+ana.String(), auditor, nil)
	if list := tokenData[[]tokenAnswer](t, w); w.Code != http.StatusOK || len(list) != 1 || list[0].ID != anaTok.ID {
		t.Fatalf("listing with users:read: %d %s", w.Code, w.Body)
	}
	if w := p.do("DELETE", "/api/api-tokens/"+anaTok.ID.String(), auditor, nil); w.Code != http.StatusNotFound {
		t.Fatalf("revoking with users:read: %d", w.Code)
	}

	// A token can revoke itself; revoking again answers the same.
	for range 2 {
		w := p.do("DELETE", "/api/api-tokens/"+anaTok.ID.String(), p.session(ana, "ana", "routes:read"), nil)
		if got := tokenData[tokenAnswer](t, w); w.Code != http.StatusOK || got.Status != "revoked" || got.RevokedAt == nil {
			t.Fatalf("revoking: %d %s", w.Code, w.Body)
		}
	}
	self := p.issue(p.session(ana, "ana", "routes:read"), "routes:read")
	if w := p.do("DELETE", "/api/api-tokens/"+self.ID.String(), self.Token, nil); w.Code != http.StatusOK {
		t.Fatalf("a token revoking itself: %d %s", w.Code, w.Body)
	}
	if w := p.do("GET", "/api/api-tokens", self.Token, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("the revoked token still authenticates: %d", w.Code)
	}
}

func TestAPITokenActionsAreAuditedAndUseIsRecorded(t *testing.T) {
	p := newTokenAPI(t)
	ana := p.user("ana", "routes:write")
	tok := p.issue(p.session(ana, "ana", "routes:write"), "routes:write")
	if w := p.do("POST", "/api/probe/audit", tok.Token, nil); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	ctx := context.Background()
	var userID uuid.UUID
	var tokenID *uuid.UUID
	var tokenName string
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := p.pool.QueryRow(ctx, `SELECT user_id, api_token_id, api_token_name FROM audit_logs
			WHERE resource_type = 'route'`).Scan(&userID, &tokenID, &tokenName)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no audit entry: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if userID != ana || tokenID == nil || *tokenID != tok.ID || tokenName != "terraform" {
		t.Fatalf("audit entry: user %s token %v %q", userID, tokenID, tokenName)
	}
	// The creation is audited, without the secret.
	var created int
	for time.Now().Before(deadline) {
		if err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM audit_logs WHERE resource_type = 'api_token'
			AND action = 'create' AND resource_id = $1 AND position($2 in details::text) = 0`, tok.ID.String(), tok.Token).Scan(&created); err != nil {
			t.Fatal(err)
		}
		if created == 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if created != 1 {
		t.Fatal("the creation was not audited, or the entry holds the secret")
	}

	var last time.Time
	var ip string
	if err := p.pool.QueryRow(ctx, `SELECT last_used_at, last_used_ip FROM api_tokens WHERE id = $1`, tok.ID).Scan(&last, &ip); err != nil {
		t.Fatalf("last use not recorded: %v", err)
	}
	if ip != "198.51.100.7" {
		t.Fatalf("last used ip %q", ip)
	}
	// Within a minute a use is not written again; after it, it is.
	p.exec(`UPDATE api_tokens SET last_used_at = NOW() - interval '30 seconds', last_used_ip = 'earlier' WHERE id = $1`, tok.ID)
	p.do("GET", "/api/api-tokens", tok.Token, nil)
	_ = p.pool.QueryRow(ctx, `SELECT last_used_ip FROM api_tokens WHERE id = $1`, tok.ID).Scan(&ip)
	if ip != "earlier" {
		t.Fatalf("use rewritten within the minute: %q", ip)
	}
	p.exec(`UPDATE api_tokens SET last_used_at = NOW() - interval '2 minutes' WHERE id = $1`, tok.ID)
	p.do("GET", "/api/api-tokens", tok.Token, nil)
	_ = p.pool.QueryRow(ctx, `SELECT last_used_ip FROM api_tokens WHERE id = $1`, tok.ID).Scan(&ip)
	if ip != "198.51.100.7" {
		t.Fatalf("use not recorded after the minute: %q", ip)
	}
}
