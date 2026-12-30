// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/middleware"
)

const portalRoutesSecret = "portal-routes-secret"

// portalRoutes serves the portal's routes as the backend registers them,
// behind the real session check, over the portalAPI fixture.
type portalRoutes struct {
	*portalAPI
	r *gin.Engine
}

func newPortalRoutes(t *testing.T) *portalRoutes {
	t.Helper()
	p := newPortalAPI(t)
	r := gin.New()
	RegisterPortalRoutes(r, p.h, portalRoutesSecret)
	return &portalRoutes{portalAPI: p, r: r}
}

// token signs a session for user holding exactly perms.
func (p *portalRoutes) token(user uuid.UUID, perms ...string) string {
	p.t.Helper()
	claims := middleware.JWTClaims{
		UserID:      user,
		Username:    "synthetic",
		Role:        "synthetic",
		Permissions: perms,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(portalRoutesSecret))
	if err != nil {
		p.t.Fatal(err)
	}
	return s
}

func (p *portalRoutes) call(token, method, path string, body any) *httptest.ResponseRecorder {
	p.t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	p.r.ServeHTTP(w, req)
	return w
}

// portalState is what a refused request must leave as it was.
type portalState struct {
	AnaName, AnaEmail string
	Subscriptions     int
	KeySealed         string
	KeyIssued         time.Time
	Version           int64
}

func (p *portalRoutes) state(sub uuid.UUID) portalState {
	p.t.Helper()
	var s portalState
	if err := p.pool.QueryRow(context.Background(), `SELECT u.display_name, u.email,
		(SELECT COUNT(*) FROM subscriptions WHERE origin = 'portal'),
		c.key_sealed, c.key_issued_at, c.version
		FROM users u, portal_credentials c WHERE u.id = $1 AND c.subscription_id = $2`, p.ana, sub).
		Scan(&s.AnaName, &s.AnaEmail, &s.Subscriptions, &s.KeySealed, &s.KeyIssued, &s.Version); err != nil {
		p.t.Fatal(err)
	}
	return s
}

// The portal's own routes need the portal permissions the account's role
// holds, whatever the role is named: portal:read to read and edit the own
// profile and list the own subscriptions, portal:subscribe as well to ask
// for a subscription and to issue a key. A refusal changes nothing.
func TestPortalRoutesNeedThePortalPermissions(t *testing.T) {
	p := newPortalRoutes(t)
	ctx := context.Background()
	if err := p.svc.SetOfferedPlans(ctx, p.api, []string{"gold"}); err != nil {
		t.Fatal(err)
	}
	developer := []string{"portal:read", "portal:subscribe"}
	apiPath := "/api/portal/apis/" + p.api.String()

	w := p.call(p.token(p.ana, developer...), "POST", apiPath+"/subscribe", gin.H{"plan_id": "gold"})
	if w.Code != http.StatusCreated {
		t.Fatalf("subscribing: %d %s", w.Code, w.Body)
	}
	sub := decode[struct {
		ID uuid.UUID `json:"id"`
	}](t, w).ID
	if _, err := p.svc.Approve(ctx, sub, p.admin); err != nil {
		t.Fatal(err)
	}
	keyPath := "/api/portal/my/subscriptions/" + sub.String() + "/key"
	if w := p.call(p.token(p.ana, developer...), "POST", keyPath, nil); w.Code != http.StatusCreated {
		t.Fatalf("issuing: %d %s", w.Code, w.Body)
	}
	before := p.state(sub)

	type route struct {
		name, method, path string
		user               uuid.UUID
		body               any
		subscribe          bool // needs portal:subscribe as well
	}
	routes := []route{
		{"read the profile", "GET", "/api/portal/my/profile", p.ana, nil, false},
		{"edit the profile", "PUT", "/api/portal/my/profile", p.ana, gin.H{"display_name": "Changed", "email": "changed@example.com"}, false},
		{"list the subscriptions", "GET", "/api/portal/my/subscriptions", p.ana, nil, false},
		{"subscribe", "POST", apiPath + "/subscribe", p.rui, gin.H{"plan_id": "gold"}, true},
		{"issue a key", "POST", keyPath, p.ana, nil, true},
	}
	refusals := []struct {
		name  string
		perms []string
	}{
		{"no portal permission", []string{"routes:read", "consumers:write", "apis:write"}},
		{"portal:subscribe alone", []string{"portal:subscribe"}},
		{"no permission", nil},
	}
	for _, rt := range routes {
		if w := p.call("", rt.method, rt.path, rt.body); w.Code != http.StatusUnauthorized || errorCode(t, w) != "UNAUTHORIZED" {
			t.Errorf("%s signed out: %d %s", rt.name, w.Code, w.Body)
		}
		for _, rf := range refusals {
			if w := p.call(p.token(rt.user, rf.perms...), rt.method, rt.path, rt.body); w.Code != http.StatusForbidden || errorCode(t, w) != "FORBIDDEN" {
				t.Errorf("%s with %s: %d %s", rt.name, rf.name, w.Code, w.Body)
			}
		}
		if rt.subscribe {
			if w := p.call(p.token(rt.user, "portal:read"), rt.method, rt.path, rt.body); w.Code != http.StatusForbidden || errorCode(t, w) != "FORBIDDEN" {
				t.Errorf("%s with portal:read alone: %d %s", rt.name, w.Code, w.Body)
			}
		}
	}
	if after := p.state(sub); after != before {
		t.Fatalf("a refused request changed the data:\n%+v\n%+v", before, after)
	}

	// Ownership still holds for an account with every portal permission.
	if w := p.call(p.token(p.rui, developer...), "POST", keyPath, nil); w.Code != http.StatusNotFound {
		t.Fatalf("another developer's key: %d %s", w.Code, w.Body)
	}
	if after := p.state(sub); after != before {
		t.Fatalf("another developer changed the key:\n%+v\n%+v", before, after)
	}

	reader := p.token(p.ana, "portal:read")
	for _, rt := range routes[:3] {
		if w := p.call(reader, rt.method, rt.path, rt.body); w.Code != http.StatusOK {
			t.Errorf("%s with portal:read: %d %s", rt.name, w.Code, w.Body)
		}
	}
	if w := p.call(p.token(p.rui, "*"), "POST", apiPath+"/subscribe", gin.H{"plan_id": "gold"}); w.Code != http.StatusCreated {
		t.Fatalf("subscribing with *: %d %s", w.Code, w.Body)
	}
	if w := p.call(p.token(p.ana, "*"), "POST", keyPath, nil); w.Code != http.StatusCreated {
		t.Fatalf("issuing with *: %d %s", w.Code, w.Body)
	}
}

// The catalog and registration stay open to visitors, signed in or not,
// whatever their permissions.
func TestPortalPublicRoutesNeedNoSession(t *testing.T) {
	p := newPortalRoutes(t)
	apiPath := "/api/portal/apis/" + p.api.String()
	for _, token := range []string{"", p.token(p.ana), "not-a-token"} {
		for _, path := range []string{"/api/portal/apis", apiPath, "/api/portal/categories", "/api/portal/stats"} {
			if w := p.call(token, "GET", path, nil); w.Code != http.StatusOK {
				t.Errorf("GET %s (token %q): %d %s", path, token, w.Code, w.Body)
			}
		}
		// The API has no specification: a 404 from the handler, not a refusal.
		if w := p.call(token, "GET", apiPath+"/spec", nil); w.Code != http.StatusNotFound {
			t.Errorf("GET spec (token %q): %d %s", token, w.Code, w.Body)
		}
		// An invalid body reaches the handler.
		if w := p.call(token, "POST", "/api/portal/register", gin.H{}); w.Code != http.StatusBadRequest {
			t.Errorf("POST register (token %q): %d %s", token, w.Code, w.Body)
		}
	}
}

// Editing the own profile on the portal changes the name and the email
// alone, never the role or whether the account is active.
func TestPortalProfileEditChangesTheNameAndEmailAlone(t *testing.T) {
	p := newPortalRoutes(t)
	ctx := context.Background()
	pool := p.pool
	read := func() (name, email string, role uuid.UUID, active bool) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT display_name, email, role_id, is_active FROM users WHERE id = $1`, p.ana).
			Scan(&name, &email, &role, &active); err != nil {
			t.Fatal(err)
		}
		return
	}
	_, _, role, _ := read()
	w := p.call(p.token(p.ana, "portal:read"), "PUT", "/api/portal/my/profile",
		gin.H{"display_name": "Ana Lima", "email": "ana.lima@example.com", "role_id": uuid.New(), "is_active": false})
	if w.Code != http.StatusOK {
		t.Fatalf("editing: %d %s", w.Code, w.Body)
	}
	if name, email, gotRole, active := read(); name != "Ana Lima" || email != "ana.lima@example.com" || gotRole != role || !active {
		t.Fatalf("after editing: %q %q %v %v", name, email, gotRole, active)
	}
	// Empty fields keep their values.
	if w := p.call(p.token(p.ana, "portal:read"), "PUT", "/api/portal/my/profile", gin.H{"display_name": "", "email": ""}); w.Code != http.StatusOK {
		t.Fatalf("empty edit: %d %s", w.Code, w.Body)
	}
	if name, email, _, _ := read(); name != "Ana Lima" || email != "ana.lima@example.com" {
		t.Fatalf("after an empty edit: %q %q", name, email)
	}
}
