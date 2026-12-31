// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// newServiceAccountAPI serves, over a real database and behind the admin
// API's authentication, what service accounts touch: their own routes,
// personal tokens, people, the account's identity, and probes that need a
// permission or write an audit entry.
func newServiceAccountAPI(t *testing.T) *tokenAPI {
	t.Helper()
	pool, _ := testdb.Pool(t)
	p := &tokenAPI{t: t, pool: pool}
	tokens := repository.NewAPITokenRepository(pool)
	users := repository.NewUserRepository(pool)
	auditor := middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop())

	gin.SetMode(gin.TestMode)
	r := gin.New()
	api := r.Group("/api", middleware.RequireAuthOrToken(tokenTestSecret, tokens, zap.NewNop()), middleware.EnvironmentContext())
	probe := func(c *gin.Context) {
		id, _ := middleware.GetUserID(c)
		c.JSON(http.StatusOK, gin.H{"user": id, "permissions": middleware.GetPermissions(c)})
	}
	api.GET("/probe/read", middleware.RequirePermission("routes:read"), probe)
	api.POST("/probe/write", middleware.RequirePermission("routes:write"), func(c *gin.Context) {
		id := "probe-route"
		auditor.LogSuccess(c, "update", "route", &id, `{"probe":true}`)
		probe(c)
	})
	api.GET("/auth/me", NewAuthHandler(nil, users, auditor, zap.NewNop()).Me)
	RegisterAPITokenRoutes(api, NewAPITokenHandler(tokens, auditor, zap.NewNop()))
	people := NewUserHandler(users, auditor, zap.NewNop())
	api.GET("/users", middleware.RequirePermission("users:read"), people.List)
	api.GET("/users/:id", middleware.RequirePermission("users:read"), people.Get)
	api.POST("/users", middleware.RequirePermission("users:write"), people.Create)
	api.PUT("/users/:id", middleware.RequirePermission("users:write"), people.Update)
	api.POST("/users/:id/reset-password", middleware.RequirePermission("users:write"), people.ResetPassword)
	api.DELETE("/users/:id", middleware.RequirePermission("users:write"), people.Delete)
	accounts := NewServiceAccountHandler(repository.NewServiceAccountRepository(pool), tokens, auditor, zap.NewNop())
	RegisterServiceAccountRoutes(api, accounts)
	RegisterServiceAccountConsoleRoutes(api, accounts)

	reg := service.NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), zap.NewNop())
	reg.SetStore(repository.NewGatewayConfigRepository(pool))
	apis := service.NewApiDefinitionService(repository.NewApiDefinitionRepository(pool),
		repository.NewApiDeploymentRepository(pool), reg, nil, zap.NewNop())
	api.POST("/apis/:id/deploy", middleware.RequirePermission("apis:write"), NewApiDefinitionHandler(apis, auditor).Deploy)
	p.r = r
	return p
}

type serviceAccountAnswer struct {
	ID          uuid.UUID  `json:"id"`
	Username    string     `json:"username"`
	DisplayName string     `json:"display_name"`
	Description string     `json:"description"`
	RoleID      uuid.UUID  `json:"role_id"`
	Status      string     `json:"status"`
	CreatedBy   *uuid.UUID `json:"created_by"`
}

// role creates a role holding perms.
func (p *tokenAPI) role(perms ...string) uuid.UUID {
	p.t.Helper()
	raw, _ := json.Marshal(perms)
	var id uuid.UUID
	if err := p.pool.QueryRow(context.Background(), `INSERT INTO roles (name, permissions) VALUES ($1, $2) RETURNING id`,
		"role-"+uuid.NewString()[:8], raw).Scan(&id); err != nil {
		p.t.Fatal(err)
	}
	return id
}

// manager is a person holding perms, and a session of theirs.
func (p *tokenAPI) manager(name string, perms ...string) (uuid.UUID, string) {
	p.t.Helper()
	id := p.user(name, perms...)
	return id, p.session(id, name, perms...)
}

func (p *tokenAPI) createAccount(session, name string, role uuid.UUID) serviceAccountAnswer {
	p.t.Helper()
	w := p.do("POST", "/api/service-accounts", session, map[string]any{
		"username": name, "display_name": strings.ToUpper(name), "description": "pipelines", "role_id": role})
	if w.Code != http.StatusCreated {
		p.t.Fatalf("creating %s: %d %s", name, w.Code, w.Body)
	}
	return tokenData[serviceAccountAnswer](p.t, w)
}

func (p *tokenAPI) issueFor(session string, account uuid.UUID, perms ...string) tokenAnswer {
	p.t.Helper()
	w := p.do("POST", fmt.Sprintf("/api/service-accounts/%s/tokens", account), session, request(perms, 30))
	if w.Code != http.StatusCreated {
		p.t.Fatalf("issuing for %s: %d %s", account, w.Code, w.Body)
	}
	return tokenData[tokenAnswer](p.t, w)
}

func (p *tokenAPI) want(what string, w interface{ Result() *http.Response }, status int) {
	p.t.Helper()
	if got := w.Result().StatusCode; got != status {
		p.t.Errorf("%s: %d, want %d", what, got, status)
	}
}

var managerPerms = []string{"service_accounts:read", "service_accounts:write", "routes:read", "routes:write", "apis:write"}

// A service account is created, used, suspended, revoked and retired by a
// person; its tokens act as it while it is active.
func TestServiceAccountLifecycle(t *testing.T) {
	p := newServiceAccountAPI(t)
	admin, session := p.manager("ana", managerPerms...)
	role := p.role("routes:read", "routes:write")
	sa := p.createAccount(session, "terrakube", role)
	if sa.Status != "active" || sa.CreatedBy == nil || *sa.CreatedBy != admin || sa.Description != "pipelines" {
		t.Fatalf("created %+v", sa)
	}
	path := "/api/service-accounts/" + sa.ID.String()
	p.want("read", p.do("GET", path, session, nil), 200)
	if list := p.do("GET", "/api/service-accounts", session, nil); !strings.Contains(list.Body.String(), sa.ID.String()) {
		t.Errorf("list %s", list.Body)
	}
	w := p.do("PATCH", path, session, map[string]any{"display_name": "Terrakube CI", "description": "prod"})
	if got := tokenData[serviceAccountAnswer](t, w); w.Code != 200 || got.DisplayName != "Terrakube CI" || got.Description != "prod" {
		t.Errorf("patch: %d %s", w.Code, w.Body)
	}

	w = p.do("POST", path+"/tokens", session, request([]string{"routes:read"}, 30))
	if w.Code != 201 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("issue: %d %q %s", w.Code, w.Header().Get("Cache-Control"), w.Body)
	}
	tok := tokenData[tokenAnswer](t, w)
	if tok.OwnerID != sa.ID || !strings.HasPrefix(tok.Token, "fogw_") {
		t.Fatalf("token %+v", tok)
	}
	if probe := p.do("GET", "/api/probe/read", tok.Token, nil); probe.Code != 200 || !strings.Contains(probe.Body.String(), sa.ID.String()) {
		t.Errorf("the token does not act as the account: %d %s", probe.Code, probe.Body)
	}
	me := tokenData[map[string]any](t, p.do("GET", "/api/auth/me", tok.Token, nil))
	if me["kind"] != "service" || fmt.Sprint(me["permissions"]) != "[routes:read]" || fmt.Sprint(me["api_token_grants"]) != "[]" {
		t.Errorf("me %v", me)
	}
	if list := p.do("GET", path+"/tokens", session, nil); list.Code != 200 || strings.Contains(list.Body.String(), tok.Token) ||
		!strings.Contains(list.Body.String(), tok.ID.String()) {
		t.Errorf("tokens: %d %s", list.Code, list.Body)
	}

	// Suspending is reversible; it stops use and issuance.
	p.want("suspend", p.do("PATCH", path, session, map[string]any{"status": "suspended"}), 200)
	p.want("a suspended account's token", p.do("GET", "/api/probe/read", tok.Token, nil), 401)
	if w := p.do("POST", path+"/tokens", session, request([]string{"routes:read"}, 30)); w.Code != 409 || errorCode(t, w) != "SERVICE_ACCOUNT_SUSPENDED" {
		t.Errorf("issue while suspended: %d %s", w.Code, w.Body)
	}
	p.want("reactivate", p.do("PATCH", path, session, map[string]any{"status": "active"}), 200)
	p.want("the token again", p.do("GET", "/api/probe/read", tok.Token, nil), 200)

	// A live token keeps the account from being retired, even suspended.
	p.want("suspend again", p.do("PATCH", path, session, map[string]any{"status": "suspended"}), 200)
	if w := p.do("DELETE", path, session, nil); w.Code != 409 || errorCode(t, w) != "TOKENS_ACTIVE" {
		t.Errorf("retire with a live token: %d %s", w.Code, w.Body)
	}
	p.want("revoke", p.do("DELETE", path+"/tokens/"+tok.ID.String(), session, nil), 200)
	p.want("reactivate after revoking", p.do("PATCH", path, session, map[string]any{"status": "active"}), 200)
	p.want("a revoked token after reactivation", p.do("GET", "/api/probe/read", tok.Token, nil), 401)

	w = p.do("DELETE", path, session, nil)
	if got := tokenData[serviceAccountAnswer](t, w); w.Code != 200 || got.Status != "retired" {
		t.Fatalf("retire: %d %s", w.Code, w.Body)
	}
	if w := p.do("PATCH", path, session, map[string]any{"status": "active"}); w.Code != 409 || errorCode(t, w) != "SERVICE_ACCOUNT_RETIRED" {
		t.Errorf("reactivate a retired account: %d %s", w.Code, w.Body)
	}
	if w := p.do("POST", path+"/tokens", session, request([]string{"routes:read"}, 30)); w.Code != 409 || errorCode(t, w) != "SERVICE_ACCOUNT_RETIRED" {
		t.Errorf("issue for a retired account: %d %s", w.Code, w.Body)
	}
	if got := tokenData[serviceAccountAnswer](t, p.do("GET", path, session, nil)); got.Status != "retired" {
		t.Errorf("retired account reads %+v", got)
	}
	// Its name stays reserved, for people and service accounts alike.
	p.want("a person with its name", p.do("POST", "/api/users", p.session(p.user("root", "users:write"), "root", "users:write"),
		map[string]any{"username": "terrakube", "display_name": "x", "password": "secret-123", "role_id": role}), 409)
	if w := p.do("POST", "/api/service-accounts", session, map[string]any{"username": "terrakube", "display_name": "x", "role_id": role}); w.Code != 409 || errorCode(t, w) != "USERNAME_TAKEN" {
		t.Errorf("a service account with its name: %d %s", w.Code, w.Body)
	}
}

// Every management write needs a person's session and service_accounts:write
// held now; reads need service_accounts:read. No token manages accounts,
// not even a personal one holding everything.
func TestServiceAccountManagementNeedsAPersonAndThePermission(t *testing.T) {
	p := newServiceAccountAPI(t)
	_, session := p.manager("ana", managerPerms...)
	role := p.role("routes:read")
	sa := p.createAccount(session, "ci", role)
	tok := p.issueFor(session, sa.ID, "routes:read")
	base := "/api/service-accounts/" + sa.ID.String()
	writes := []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/service-accounts", map[string]any{"username": "other", "display_name": "o", "role_id": role}},
		{"PATCH", base, map[string]any{"description": "changed"}},
		{"DELETE", base, nil},
		{"POST", base + "/tokens", request([]string{"routes:read"}, 30)},
		{"DELETE", base + "/tokens/" + tok.ID.String(), nil},
	}
	reads := []string{"/api/service-accounts", base, base + "/tokens"}

	_, readOnly := p.manager("reader", "service_accounts:read", "routes:read")
	root := p.user("root", "*")
	personal := p.issue(p.session(root, "root", "*"), "*")
	_, usersAdmin := p.manager("people-admin", "users:read", "users:write", "routes:read")
	for _, w := range writes {
		p.want(w.method+" "+w.path+" without credentials", p.do(w.method, w.path, "", w.body), 401)
		p.want(w.method+" "+w.path+" read only", p.do(w.method, w.path, readOnly, w.body), 403)
		p.want(w.method+" "+w.path+" with a personal token holding *", p.do(w.method, w.path, personal.Token, w.body), 403)
		p.want(w.method+" "+w.path+" with the account's token", p.do(w.method, w.path, tok.Token, w.body), 403)
		p.want(w.method+" "+w.path+" with users:write alone", p.do(w.method, w.path, usersAdmin, w.body), 403)
	}
	for _, path := range reads {
		p.want("read "+path+" without credentials", p.do("GET", path, "", nil), 401)
		p.want("read "+path+" with users:read alone", p.do("GET", path, usersAdmin, nil), 403)
		p.want("read "+path, p.do("GET", path, readOnly, nil), 200)
		p.want("read "+path+" with a personal token", p.do("GET", path, personal.Token, nil), 200)
	}

	// The session still says service_accounts:write; the role no longer does.
	demoted, demotedSession := p.manager("demoted", managerPerms...)
	p.exec(`UPDATE roles SET permissions = '["service_accounts:read","routes:read"]' WHERE id = (SELECT role_id FROM users WHERE id = $1)`, demoted)
	for _, w := range writes {
		p.want(w.method+" "+w.path+" after losing the permission", p.do(w.method, w.path, demotedSession, w.body), 403)
	}
	gone, goneSession := p.manager("gone", managerPerms...)
	p.exec(`UPDATE users SET is_active = FALSE WHERE id = $1`, gone)
	p.want("a deactivated manager", p.do("POST", "/api/service-accounts", goneSession,
		map[string]any{"username": "late", "display_name": "l", "role_id": role}), 403)
	if got := tokenData[serviceAccountAnswer](t, p.do("GET", base, session, nil)); got.Description != "pipelines" || got.Status != "active" {
		t.Errorf("a refused write changed the account: %+v", got)
	}
	p.want("the token after the refusals", p.do("GET", "/api/probe/read", tok.Token, nil), 200)
}

// What a service account is given never exceeds what its grantor holds in
// the session and in the current role; a token for it never holds the
// wildcard or the power to manage accounts.
func TestServiceAccountGrantsNeverExceedTheGrantor(t *testing.T) {
	p := newServiceAccountAPI(t)
	_, session := p.manager("ana", managerPerms...)
	narrow := p.role("routes:read")
	wide := p.role("routes:read", "users:read")
	wildcard := p.role("*")

	p.want("a role beyond the grantor", p.do("POST", "/api/service-accounts", session,
		map[string]any{"username": "wide", "display_name": "w", "role_id": wide}), 403)
	p.want("the wildcard role", p.do("POST", "/api/service-accounts", session,
		map[string]any{"username": "all", "display_name": "a", "role_id": wildcard}), 403)
	sa := p.createAccount(session, "ci", narrow)
	path := "/api/service-accounts/" + sa.ID.String()
	p.want("a wider role later", p.do("PATCH", path, session, map[string]any{"role_id": wide}), 403)
	p.want("a role that does not exist", p.do("PATCH", path, session, map[string]any{"role_id": uuid.New()}), 400)

	// Within the session but no longer within the grantor's role.
	_, stale := p.manager("stale", append(managerPerms, "users:read")...)
	p.exec(`UPDATE roles SET permissions = $1 WHERE id = (SELECT role_id FROM users WHERE username = 'stale')`, managerPerms)
	p.want("a role the grantor's current role lacks", p.do("PATCH", path, stale, map[string]any{"role_id": wide}), 403)

	// Reactivating gives the account its role back: the same ceiling.
	_, lesser := p.manager("lesser", "service_accounts:read", "service_accounts:write")
	p.want("suspend", p.do("PATCH", path, session, map[string]any{"status": "suspended"}), 200)
	p.want("reactivate beyond the grantor", p.do("PATCH", path, lesser, map[string]any{"status": "active"}), 403)
	p.want("reactivate", p.do("PATCH", path, session, map[string]any{"status": "active"}), 200)

	p.want("a token beyond the account's role", p.do("POST", path+"/tokens", session, request([]string{"routes:write"}, 30)), 403)
	p.want("a token beyond the grantor", p.do("POST", path+"/tokens", lesser, request([]string{"routes:read"}, 30)), 403)
	_, root := p.manager("root", "*")
	everything := p.createAccount(root, "everything", wildcard)
	for _, perm := range []string{"*", "users:write", "service_accounts:write"} {
		if w := p.do("POST", "/api/service-accounts/"+everything.ID.String()+"/tokens", root, request([]string{perm}, 30)); w.Code != 400 {
			t.Errorf("a service account token with %s: %d %s", perm, w.Code, w.Body)
		}
	}
	p.want("a token for over a year", p.do("POST", path+"/tokens", session, request([]string{"routes:read"}, 400)), 400)
	var tokens int
	if err := p.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM api_tokens`).Scan(&tokens); err != nil {
		t.Fatal(err)
	}
	if tokens != 0 {
		t.Errorf("%d tokens issued by refused requests", tokens)
	}
}

// A token is managed under its own account alone.
func TestServiceAccountTokensStayWithTheirAccount(t *testing.T) {
	p := newServiceAccountAPI(t)
	ana, session := p.manager("ana", managerPerms...)
	role := p.role("routes:read")
	a := p.createAccount(session, "a", role)
	b := p.createAccount(session, "b", role)
	tb := p.issueFor(session, b.ID, "routes:read")
	personal := p.issue(session, "routes:read")
	for _, id := range []uuid.UUID{tb.ID, personal.ID} {
		p.want("revoke "+id.String()+" under another account", p.do("DELETE", "/api/service-accounts/"+a.ID.String()+"/tokens/"+id.String(), session, nil), 404)
	}
	if list := p.do("GET", "/api/service-accounts/"+a.ID.String()+"/tokens", session, nil); strings.Contains(list.Body.String(), tb.ID.String()) {
		t.Errorf("a lists b's token: %s", list.Body)
	}
	p.want("b's token", p.do("GET", "/api/probe/read", tb.Token, nil), 200)
	p.want("the personal token", p.do("GET", "/api/probe/read", personal.Token, nil), 200)
	p.want("a person under service accounts", p.do("GET", "/api/service-accounts/"+ana.String(), session, nil), 404)
	p.want("a person's tokens under service accounts", p.do("GET", "/api/service-accounts/"+ana.String()+"/tokens", session, nil), 404)
	p.want("patch a person under service accounts", p.do("PATCH", "/api/service-accounts/"+ana.String(), session, map[string]any{"status": "suspended"}), 404)
	p.want("retire a person", p.do("DELETE", "/api/service-accounts/"+ana.String(), session, nil), 404)
	p.want("issue for a person", p.do("POST", "/api/service-accounts/"+ana.String()+"/tokens", session, request([]string{"routes:read"}, 30)), 404)
	p.want("the manager after all that", p.do("GET", "/api/probe/read", session, nil), 200)
}

// The personal token routes manage people's tokens alone: no owner_id, ID
// or token of a service account reaches its tokens there.
func TestPersonalTokenRoutesManageNoServiceAccount(t *testing.T) {
	p := newServiceAccountAPI(t)
	_, session := p.manager("ana", append(managerPerms, "users:read", "users:write")...)
	sa := p.createAccount(session, "ci", p.role("routes:read"))
	tok := p.issueFor(session, sa.ID, "routes:read")

	before := p.tokenCount()
	body := request([]string{"routes:read"}, 30)
	body["owner_id"] = sa.ID
	p.want("a personal token for a service account", p.do("POST", "/api/api-tokens", session, body), 400)
	if p.tokenCount() != before {
		t.Error("a token was issued through the personal routes")
	}
	if w := p.do("GET", "/api/api-tokens?owner_id="+sa.ID.String(), session, nil); w.Code != 200 || strings.Contains(w.Body.String(), tok.ID.String()) {
		t.Errorf("list by owner_id: %d %s", w.Code, w.Body)
	}
	p.want("read its token as a person's", p.do("GET", "/api/api-tokens/"+tok.ID.String(), session, nil), 404)
	p.want("revoke its token as a person's", p.do("DELETE", "/api/api-tokens/"+tok.ID.String(), session, nil), 404)
	p.want("the account's own tokens, implicitly", p.do("GET", "/api/api-tokens", tok.Token, nil), 403)
	p.want("the account's token by its ID", p.do("GET", "/api/api-tokens/"+tok.ID.String(), tok.Token, nil), 403)
	p.want("revoking itself", p.do("DELETE", "/api/api-tokens/"+tok.ID.String(), tok.Token, nil), 403)
	p.want("the token after all that", p.do("GET", "/api/probe/read", tok.Token, nil), 200)
}

// The people routes show and change people alone.
func TestPeopleRoutesShowNoServiceAccount(t *testing.T) {
	p := newServiceAccountAPI(t)
	_, session := p.manager("ana", append(managerPerms, "users:read", "users:write")...)
	role := p.role("routes:read")
	sa := p.createAccount(session, "terrakube", role)
	tok := p.issueFor(session, sa.ID, "routes:read")

	var people int
	if err := p.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM users WHERE kind = 'person'`).Scan(&people); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"", "?search=terra", "?page_size=100"} {
		w := p.do("GET", "/api/users"+q, session, nil)
		var body struct {
			Data  []map[string]any
			Total int
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 {
			t.Fatalf("%s: %d %s", q, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), sa.ID.String()) || (q != "?search=terra" && body.Total != people) {
			t.Errorf("people %q: total %d of %d people: %s", q, body.Total, people, w.Body)
		}
	}
	id := "/api/users/" + sa.ID.String()
	p.want("read it as a person", p.do("GET", id, session, nil), 404)
	p.want("change it as a person", p.do("PUT", id, session, map[string]any{"display_name": "hijacked", "role_id": role}), 404)
	p.want("give it a password", p.do("POST", id+"/reset-password", session, map[string]any{"new_password": "secret-123"}), 404)
	p.want("delete it as a person", p.do("DELETE", id, session, nil), 404)
	if got := tokenData[serviceAccountAnswer](t, p.do("GET", "/api/service-accounts/"+sa.ID.String(), session, nil)); got.DisplayName != "TERRAKUBE" {
		t.Errorf("the account changed: %+v", got)
	}
	var hasPassword bool
	if err := p.pool.QueryRow(context.Background(), `SELECT password_hash IS NOT NULL FROM users WHERE id = $1`, sa.ID).Scan(&hasPassword); err != nil || hasPassword {
		t.Errorf("password %v %v", hasPassword, err)
	}
	p.want("its token", p.do("GET", "/api/probe/read", tok.Token, nil), 200)

	// No request chooses the kind of an account it creates.
	w := p.do("POST", "/api/users", session, map[string]any{"username": "bob", "display_name": "Bob", "password": "secret-123",
		"role_id": role, "is_active": true, "kind": "service"})
	if got := tokenData[map[string]any](t, w); w.Code != 201 || got["kind"] != "person" {
		t.Errorf("a person created with kind service: %d %s", w.Code, w.Body)
	}
}

// A service account does not depend on the people who created it or issued
// its tokens: their deactivation or deletion leaves it working.
func TestAServiceAccountOutlivesThePeopleAroundIt(t *testing.T) {
	p := newServiceAccountAPI(t)
	ctx := context.Background()
	creator, creatorSession := p.manager("creator", managerPerms...)
	issuer, issuerSession := p.manager("issuer", managerPerms...)
	_, root := p.manager("root", "*")
	sa := p.createAccount(creatorSession, "terrakube", p.role("routes:read"))
	tok := p.issueFor(issuerSession, sa.ID, "routes:read")
	if tok.ID == uuid.Nil || creator == issuer || creator == sa.ID {
		t.Fatal("three identities expected")
	}
	for _, person := range []uuid.UUID{creator, issuer} {
		p.want("deactivate "+person.String(), p.do("PUT", "/api/users/"+person.String(), root, map[string]any{"is_active": false}), 200)
	}
	p.want("the token after its people left", p.do("GET", "/api/probe/read", tok.Token, nil), 200)

	// The creator's audit history keeps the account from being deleted;
	// both stay.
	waitAudit(t, p, `user_id = $1 AND resource_type = 'service_account'`, creator)
	if w := p.do("DELETE", "/api/users/"+creator.String(), root, nil); w.Code == 200 {
		t.Errorf("a person with history deleted: %s", w.Body)
	}
	var left int
	if err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE id = $1`, creator).Scan(&left); err != nil || left != 1 {
		t.Errorf("creator rows %d %v", left, err)
	}

	// A person without history is deleted; the account keeps working.
	var plain uuid.UUID
	if err := p.pool.QueryRow(ctx, `INSERT INTO users (username, display_name, role_id) SELECT 'plain', 'Plain', role_id
		FROM users WHERE id = $1 RETURNING id`, creator).Scan(&plain); err != nil {
		t.Fatal(err)
	}
	p.exec(`UPDATE users SET created_by = $1 WHERE id = $2`, plain, sa.ID)
	p.want("delete a person without history", p.do("DELETE", "/api/users/"+plain.String(), root, nil), 200)
	if got := tokenData[serviceAccountAnswer](t, p.do("GET", "/api/service-accounts/"+sa.ID.String(), root, nil)); got.CreatedBy != nil || got.Status != "active" {
		t.Errorf("after its creator was deleted: %+v", got)
	}
	p.want("the token after its creator was deleted", p.do("GET", "/api/probe/read", tok.Token, nil), 200)
}

// A token acts with what both it and the account's current role hold, and
// never more than it was given.
func TestServiceAccountAuthorityIsCurrent(t *testing.T) {
	p := newServiceAccountAPI(t)
	_, session := p.manager("ana", append(managerPerms, "users:read")...)
	role := p.role("routes:read", "routes:write")
	sa := p.createAccount(session, "ci", role)
	tok := p.issueFor(session, sa.ID, "routes:read", "routes:write")
	p.want("write", p.do("POST", "/api/probe/write", tok.Token, nil), 200)

	p.exec(`UPDATE roles SET permissions = '["routes:read","users:read"]' WHERE id = $1`, role)
	p.want("write after the role lost it", p.do("POST", "/api/probe/write", tok.Token, nil), 403)
	p.want("read", p.do("GET", "/api/probe/read", tok.Token, nil), 200)
	me := tokenData[map[string]any](t, p.do("GET", "/api/auth/me", tok.Token, nil))
	if fmt.Sprint(me["permissions"]) != "[routes:read]" {
		t.Errorf("the token gained what its role gained: %v", me["permissions"])
	}

	readOnly := p.role("routes:read")
	p.exec(`UPDATE roles SET permissions = '["routes:read","routes:write"]' WHERE id = $1`, role)
	p.want("a narrower role", p.do("PATCH", "/api/service-accounts/"+sa.ID.String(), session, map[string]any{"role_id": readOnly}), 200)
	p.want("write after the role changed", p.do("POST", "/api/probe/write", tok.Token, nil), 403)
	p.exec(`UPDATE users SET is_active = FALSE WHERE id = $1`, sa.ID)
	p.want("an inactive account", p.do("GET", "/api/probe/read", tok.Token, nil), 401)
}

// deployIn deploys the API in env with bearer.
func (p *tokenAPI) deployIn(env, api uuid.UUID, bearer string) *httptest.ResponseRecorder {
	p.t.Helper()
	req := httptest.NewRequest("POST", "/api/apis/"+api.String()+"/deploy", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("X-Environment-ID", env.String())
	w := httptest.NewRecorder()
	p.r.ServeHTTP(w, req)
	return w
}

// waitAudit waits for the asynchronous audit entry where holds.
func waitAudit(t *testing.T, p *tokenAPI, where string, args ...any) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var raw []byte
		err := p.pool.QueryRow(context.Background(), `SELECT to_jsonb(a) FROM audit_logs a WHERE `+where+` ORDER BY created_at DESC LIMIT 1`, args...).Scan(&raw)
		if err == nil {
			var entry map[string]any
			_ = json.Unmarshal(raw, &entry)
			return entry
		}
		if time.Now().After(deadline) {
			t.Fatalf("no audit entry where %s: %v", where, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// What a service account does is its own, by the token it used; what a
// person does to it is the person's, with the account as the target.
func TestServiceAccountActionsAreAttributed(t *testing.T) {
	p := newServiceAccountAPI(t)
	ctx := context.Background()
	ana, session := p.manager("ana", managerPerms...)
	sa := p.createAccount(session, "ci", p.role("routes:read", "routes:write", "apis:write"))
	tok := p.issueFor(session, sa.ID, "routes:write", "apis:write")

	created := waitAudit(t, p, `resource_type = 'service_account' AND action = 'create'`)
	if created["user_id"] != ana.String() || created["actor_kind"] != "person" || created["resource_id"] != sa.ID.String() {
		t.Errorf("creation audited as %v", created)
	}
	issued := waitAudit(t, p, `resource_type = 'api_token' AND action = 'create'`)
	if issued["user_id"] != ana.String() || issued["actor_kind"] != "person" || !strings.Contains(fmt.Sprint(issued["details"]), sa.ID.String()) {
		t.Errorf("issuance audited as %v", issued)
	}
	p.want("act", p.do("POST", "/api/probe/write", tok.Token, nil), 200)
	acted := waitAudit(t, p, `resource_type = 'route'`)
	if acted["user_id"] != sa.ID.String() || acted["actor_kind"] != "service" || acted["api_token_id"] != tok.ID.String() {
		t.Errorf("the account's action audited as %v", acted)
	}

	// A deployment made by the account is the account's.
	env := testdb.Env(t, p.pool, "sa-deploy")
	api := &model.ApiDefinition{Name: "orders", SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"orders","endpoint":{"nodes":{"example:80":1}},"flows":[{"id":"f1","name":"list","entrypoint":{"uri":"/orders","methods":["GET"]}}]}`)}
	if err := repository.NewApiDefinitionRepository(p.pool).Create(ctx, api); err != nil {
		t.Fatal(err)
	}
	w := p.deployIn(env, api.ID, tok.Token)
	if w.Code != 200 {
		t.Fatalf("deploy: %d %s", w.Code, w.Body)
	}
	var by *uuid.UUID
	if err := p.pool.QueryRow(ctx, `SELECT deployed_by FROM api_deployments WHERE api_definition_id = $1 AND environment_id = $2`,
		api.ID, env).Scan(&by); err != nil {
		t.Fatal(err)
	}
	if by == nil || *by != sa.ID {
		t.Errorf("deployed_by %v, want the account", by)
	}
	deployed := waitAudit(t, p, `resource_type = 'api_definition' AND action = 'DEPLOY'`)
	if deployed["actor_kind"] != "service" || deployed["user_id"] != sa.ID.String() {
		t.Errorf("the deployment audited as %v", deployed)
	}
}

// The portal neither signs up a developer under a service account's name
// nor counts a service account among its developers.
func TestThePortalKnowsNoServiceAccount(t *testing.T) {
	p := newRegistration(t)
	p.exec(`INSERT INTO users (username, display_name, role_id, kind)
		SELECT 'terrakube', 'Terrakube', id, 'service' FROM roles WHERE name = 'developer'`)
	refusedWith(t, p.register("terrakube", "bot@example.com"), "username already taken")
	if n := p.count(`SELECT COUNT(*) FROM users WHERE username = 'terrakube' AND kind = 'service'`); n != 1 {
		t.Errorf("%d service accounts named terrakube", n)
	}
	_, developers, err := repository.NewPortalRepository(p.pool).GetPortalStats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := p.count(`SELECT COUNT(*) FROM users u JOIN roles r ON r.id = u.role_id
		WHERE r.name = 'developer' AND u.is_active AND u.kind = 'person'`); developers != want {
		t.Errorf("%d developers counted, %d people", developers, want)
	}
}
