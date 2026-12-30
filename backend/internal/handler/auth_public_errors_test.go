// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/crypto/bcrypt"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// Sign-in answers carry a stable public message. Anything the server did not
// expect is a 5xx whose detail stays in the server's log.

type authFixture struct {
	oauthHandler *OAuthAuthHandler
	pool         *pgxpool.Pool
	users        *repository.UserRepository
	oauth        *repository.OAuthProviderRepository
	router       *gin.Engine
	logs         *observer.ObservedLogs
	role         uuid.UUID
}

func newAuthFixture(t *testing.T) *authFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	pool, _ := testdb.Pool(t)
	users := repository.NewUserRepository(pool)
	oauthRepo := repository.NewOAuthProviderRepository(pool)
	cfg := &config.AuthConfig{JWTSecret: "test-secret-for-auth-errors", JWTExpiryMinutes: 15, RefreshExpiryDays: 1,
		OAuthRedirectURIs: []string{consoleCallback, otherCallback}}
	core, logs := observer.New(zap.DebugLevel)
	logger := zap.New(core)
	auth := service.NewAuthService(users, cfg)
	oauthSvc := service.NewOAuthService(oauthRepo, users, auth, cfg, logger)

	r := gin.New()
	h := NewAuthHandler(auth, users, nil, logger)
	o := NewOAuthAuthHandler(oauthSvc, logger)
	r.POST("/login", h.Login)
	r.POST("/refresh", h.Refresh)
	r.GET("/oauth/providers", o.ListEnabled)
	r.GET("/oauth/:provider/authorize", o.Authorize)
	r.POST("/oauth/:provider/callback", o.Callback)

	role, err := users.GetRoleByName(context.Background(), "viewer")
	if err != nil || role == nil {
		t.Fatalf("viewer role: %v", err)
	}
	return &authFixture{oauthHandler: o, pool: pool, users: users, oauth: oauthRepo, router: r, logs: logs, role: role.ID}
}

func (f *authFixture) user(t *testing.T, name, password string, active bool) *model.User {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	h := string(hash)
	email := name + "@example.test"
	u := &model.User{Username: name, Email: &email, DisplayName: name, PasswordHash: &h, RoleID: f.role, IsActive: active}
	if err := f.users.Create(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	return u
}

// The console's callback addresses that the fixture allows.
const (
	consoleCallback = "https://console.example.test/cb"
	otherCallback   = "https://other.example.test/cb"
)

// begin starts a sign-in at provider and returns the body that completes it
// at the callback.
func (f *authFixture) begin(t *testing.T, provider string) map[string]string {
	t.Helper()
	got := f.do(t, http.MethodGet, "/oauth/"+provider+"/authorize?redirect_uri="+url.QueryEscape(consoleCallback), nil)
	var out struct {
		Data struct {
			URL     string `json:"url"`
			State   string `json:"state"`
			Binding string `json:"binding"`
		} `json:"data"`
	}
	if got.status != http.StatusOK || json.Unmarshal([]byte(got.body), &out) != nil {
		t.Fatalf("authorize: %d %s", got.status, got.body)
	}
	return map[string]string{"code": "c", "state": out.Data.State, "binding": out.Data.Binding, "redirect_uri": consoleCallback}
}

type answer struct {
	cacheControl string
	status       int
	body         string
	code         string
	msg          string
}

func (f *authFixture) do(t *testing.T, method, path string, body any) answer {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	var out model.ErrorResponse
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return answer{cacheControl: w.Header().Get("Cache-Control"), status: w.Code, body: w.Body.String(), code: out.Error.Code, msg: out.Error.Message}
}

func expect(t *testing.T, got answer, status int, msg string) {
	t.Helper()
	if got.status != status || got.msg != msg {
		t.Fatalf("got %d %q (%s), want %d %q", got.status, got.msg, got.body, status, msg)
	}
}

// expectInternal checks a generic 5xx whose detail reached the log only.
func expectInternal(t *testing.T, f *authFixture, got answer, status int, msg string, hidden ...string) {
	t.Helper()
	expect(t, got, status, msg)
	for _, h := range hidden {
		if strings.Contains(got.body, h) {
			t.Fatalf("answer shows %q: %s", h, got.body)
		}
	}
	if f.logs.Len() == 0 {
		t.Fatal("the failure was not logged")
	}
	logged := ""
	for _, e := range f.logs.All() {
		for _, fl := range e.Context {
			if fl.Interface != nil {
				if err, ok := fl.Interface.(error); ok {
					logged += err.Error()
				}
			}
			logged += fl.String
		}
	}
	for _, h := range hidden {
		if !strings.Contains(logged, h) {
			t.Fatalf("the log lacks %q: %s", h, logged)
		}
	}
}

func TestLoginRefusalsAreStable(t *testing.T) {
	f := newAuthFixture(t)
	f.user(t, "ana", "right-password", true)
	f.user(t, "off", "right-password", false)
	totp := f.user(t, "two", "right-password", true)
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE users SET totp_enabled = true, totp_secret = 'JBSWY3DPEHPK3PXP' WHERE id = $1`, totp.ID); err != nil {
		t.Fatal(err)
	}
	login := func(user, password string) answer {
		return f.do(t, http.MethodPost, "/login", map[string]string{"username": user, "password": password})
	}

	expect(t, login("nobody", "whatever"), http.StatusUnauthorized, "invalid credentials")
	expect(t, login("ana", "wrong-password"), http.StatusUnauthorized, "invalid credentials")
	// A disabled account is not revealed to someone who lacks its password.
	expect(t, login("off", "wrong-password"), http.StatusUnauthorized, "invalid credentials")
	expect(t, login("off", "right-password"), http.StatusUnauthorized, "account is disabled")
	// The console asks for the second factor on this exact message.
	expect(t, login("two", "right-password"), http.StatusUnauthorized, "totp_required")
	if got := login("ana", "right-password"); got.status != http.StatusOK {
		t.Fatalf("a good sign-in failed: %d %s", got.status, got.body)
	}
	if f.logs.Len() != 0 {
		t.Fatalf("refusals are not server failures, yet were logged: %v", f.logs.All())
	}
}

func TestLoginFailureIsGeneric(t *testing.T) {
	f := newAuthFixture(t)
	f.pool.Close() // every query now fails inside the server
	got := f.do(t, http.MethodPost, "/login", map[string]string{"username": "ana", "password": "x"})
	expectInternal(t, f, got, http.StatusInternalServerError, "internal error", "closed pool")
	if got.code != "INTERNAL" {
		t.Fatalf("code %q", got.code)
	}
}

func TestRefreshRefusalsAreStable(t *testing.T) {
	f := newAuthFixture(t)
	u := f.user(t, "ana", "right-password", true)
	expired := "expired-refresh-token"
	sum := sha256.Sum256([]byte(expired))
	if err := f.users.CreateRefreshToken(context.Background(), &model.RefreshToken{
		ID: uuid.New(), UserID: u.ID, TokenHash: hex.EncodeToString(sum[:]), ExpiresAt: time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	refresh := func(token string) answer {
		return f.do(t, http.MethodPost, "/refresh", map[string]string{"refresh_token": token})
	}
	expect(t, refresh("unknown-token"), http.StatusUnauthorized, "invalid refresh token")
	expect(t, refresh(expired), http.StatusUnauthorized, "invalid refresh token")

	f.pool.Close()
	expectInternal(t, f, refresh("unknown-token"), http.StatusInternalServerError, "internal error", "closed pool")
}

// provider registers an OIDC provider whose endpoints are the test server's.
func (f *authFixture) provider(t *testing.T, idp *httptest.Server) {
	t.Helper()
	extra, _ := json.Marshal(map[string]string{
		"authorization_url": idp.URL + "/authorize",
		"token_url":         idp.URL + "/token",
		"userinfo_url":      idp.URL + "/userinfo",
	})
	if err := f.oauth.Create(context.Background(), &model.OAuthProvider{
		Provider: "oidc", DisplayName: "Test IdP", ClientID: "client", ClientSecret: "client-secret",
		Scopes: []string{"openid"}, ExtraConfig: extra, IsEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
}

func idp(t *testing.T, token, userinfo http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/token", token)
	mux.HandleFunc("/userinfo", userinfo)
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func grant(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer","expires_in":3600}`))
}

func TestOAuthCallbackHidesTheProvider(t *testing.T) {
	// Only an attempt that this server started reaches the provider.
	callback := map[string]string{"code": "c", "state": "unknown", "binding": "unknown", "redirect_uri": consoleCallback}

	t.Run("a refusal of the identity provider", func(t *testing.T) {
		f := newAuthFixture(t)
		f.provider(t, idp(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"IDP-SECRET-DETAIL"}`))
		}, grant))
		got := f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc"))
		expectProvider(t, f, got, http.StatusUnauthorized, "token exchange (HTTP 400)")
	})

	t.Run("an identity provider that cannot be reached", func(t *testing.T) {
		f := newAuthFixture(t)
		s := idp(t, grant, grant)
		f.provider(t, s)
		s.Close()
		got := f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc"))
		expectProvider(t, f, got, http.StatusBadGateway, "token exchange failed")
	})

	t.Run("a failing userinfo endpoint", func(t *testing.T) {
		f := newAuthFixture(t)
		f.provider(t, idp(t, grant, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("USERINFO-SECRET-BODY"))
		}))
		got := f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc"))
		expectProvider(t, f, got, http.StatusBadGateway, "userinfo (HTTP 500)")
	})

	t.Run("an identity with no account", func(t *testing.T) {
		f := newAuthFixture(t)
		f.provider(t, idp(t, grant, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sub":"someone","email":"someone@example.test"}`))
		}))
		got := f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc"))
		expect(t, got, http.StatusUnauthorized, "no account linked to this oidc identity; contact an administrator")
	})

	t.Run("an unknown provider", func(t *testing.T) {
		f := newAuthFixture(t)
		expect(t, f.do(t, http.MethodPost, "/oauth/nope/callback", callback), http.StatusUnauthorized, "provider not found or disabled")
		expect(t, f.do(t, http.MethodGet, "/oauth/nope/authorize?redirect_uri=https://x.example.test", nil),
			http.StatusBadRequest, "provider not found or disabled")
	})

	t.Run("a server failure", func(t *testing.T) {
		f := newAuthFixture(t)
		f.pool.Close()
		expectInternal(t, f, f.do(t, http.MethodPost, "/oauth/oidc/callback", callback),
			http.StatusInternalServerError, "internal error", "closed pool")
		expectInternal(t, f, f.do(t, http.MethodGet, "/oauth/providers", nil),
			http.StatusInternalServerError, "internal error", "closed pool")
		expectInternal(t, f, f.do(t, http.MethodGet, "/oauth/oidc/authorize?redirect_uri=https://x.example.test", nil),
			http.StatusInternalServerError, "internal error", "closed pool")
	})
	t.Run("a throttled provider", func(t *testing.T) {
		f := newAuthFixture(t)
		f.provider(t, idp(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("IDP-SECRET-DETAIL"))
		}, grant))
		got := f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc"))
		expectProvider(t, f, got, http.StatusBadGateway, "token exchange (HTTP 429)")
	})

	t.Run("userinfo larger than one MiB", func(t *testing.T) {
		f := newAuthFixture(t)
		f.provider(t, idp(t, grant, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"sub":"sample","name":"` + strings.Repeat("x", 1<<20) + `"}`))
		}))
		got := f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc"))
		expectProvider(t, f, got, http.StatusBadGateway, "userinfo too large")
	})

	t.Run("userinfo without a provider subject", func(t *testing.T) {
		f := newAuthFixture(t)
		f.provider(t, idp(t, grant, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		}))
		got := f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc"))
		expectProvider(t, f, got, http.StatusBadGateway, "missing subject")
	})
	// A failed link write: TestOAuthLinkWriteFailure.
}

// Provider diagnostics contain a stage and status, never the raw response or URL.
func expectProvider(t *testing.T, f *authFixture, got answer, status int, stage string) {
	t.Helper()
	msg := "the identity provider did not answer as expected"
	if status == http.StatusUnauthorized {
		msg = "the identity provider refused the sign-in"
	}
	expect(t, got, status, msg)
	var log strings.Builder
	for _, e := range f.logs.All() {
		log.WriteString(e.Message)
		for _, field := range e.Context {
			log.WriteString(field.String)
			if err, ok := field.Interface.(error); ok {
				log.WriteString(err.Error())
			}
		}
	}
	for _, value := range []string{"IDP-SECRET-DETAIL", "USERINFO-SECRET-BODY", "127.0.0.1"} {
		if strings.Contains(log.String(), value) || strings.Contains(got.body, value) {
			t.Fatal("unexpected provider detail in log or public response")
		}
	}
	if !strings.Contains(log.String(), stage) {
		t.Fatalf("expected a safe diagnostic for %q", stage)
	}
}

func TestRegisterValidationIsPublic(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/register", (&PortalHandler{}).Register)
	f := &authFixture{router: r}
	got := f.do(t, http.MethodPost, "/register", map[string]string{"username": "a"})
	expect(t, got, http.StatusBadRequest, "Invalid request body")
}

func TestRefreshNeedsSuccessfulRevocation(t *testing.T) {
	f := newAuthFixture(t)
	u := f.user(t, "ana", "right-password", true)
	ctx := context.Background()
	sum := sha256.Sum256([]byte("fixture"))
	if err := f.users.CreateRefreshToken(ctx, &model.RefreshToken{
		ID: uuid.New(), UserID: u.ID, TokenHash: hex.EncodeToString(sum[:]), ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	// Only the update fails, on this test's disposable database.
	if _, err := f.pool.Exec(ctx, `ALTER TABLE refresh_tokens ADD CHECK (revoked_at IS NULL)`); err != nil {
		t.Fatal(err)
	}
	got := f.do(t, http.MethodPost, "/refresh", map[string]string{"refresh_token": "fixture"})
	if got.status != http.StatusInternalServerError || got.msg != "internal error" {
		t.Fatalf("refresh with failed database update: status %d, want 500", got.status)
	}
}
