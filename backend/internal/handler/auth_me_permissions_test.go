// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

type meAnswer struct {
	Username    string   `json:"username"`
	Permissions []string `json:"permissions"`
}

// The console offers in a token only what the caller holds: /auth/me
// answers the permissions the request acts with, a session's or, for a
// token, those it shares with its owner's role.
func TestAuthMeAnswersTheEffectivePermissions(t *testing.T) {
	p := newTokenAPI(t)
	ana := p.user("ana", "routes:read", "routes:write", "users:read")
	session := p.session(ana, "ana", "routes:read", "routes:write", "users:read")

	w := p.do("GET", "/api/auth/me", session, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	me := tokenData[meAnswer](t, w)
	slices.Sort(me.Permissions)
	if me.Username != "ana" || !slices.Equal(me.Permissions, []string{"routes:read", "routes:write", "users:read"}) {
		t.Fatalf("session: %+v", me)
	}
	if body := w.Body.String(); strings.Contains(body, "password") || strings.Contains(body, "totp_secret") {
		t.Fatalf("secrets in %s", body)
	}

	tok := p.issue(session, "routes:read", "users:read")
	p.exec(`UPDATE roles SET permissions = '["routes:read","routes:write"]' WHERE name = 'ana'`)
	w = p.do("GET", "/api/auth/me", tok.Token, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("token: %d %s", w.Code, w.Body)
	}
	if me := tokenData[meAnswer](t, w); !slices.Equal(me.Permissions, []string{"routes:read"}) {
		t.Fatalf("token acts with %v, want [routes:read]", me.Permissions)
	}

	// No permissions is an empty list, not a missing field.
	bob := p.user("bob")
	w = p.do("GET", "/api/auth/me", p.session(bob, "bob"), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"permissions":[]`) {
		t.Fatalf("no permissions: %d %s", w.Code, w.Body)
	}
}

// A role change does not rewrite an existing session, but issuance checks
// both. A token or an inactive account cannot issue anything.
func TestAuthMeSeparatesTokenGrantsFromActingPermissions(t *testing.T) {
	p := newTokenAPI(t)
	ana := p.user("ana", "*")
	session := p.session(ana, "ana", "*")
	read := p.session(ana, "ana", "routes:read")
	tok := p.issue(session, "routes:read")
	check := func(label, bearer string, acting, grants []string) {
		t.Helper()
		w := p.do("GET", "/api/auth/me", bearer, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d", label, w.Code)
		}
		got := tokenData[struct {
			Permissions []string `json:"permissions"`
			Grants      []string `json:"api_token_grants"`
		}](t, w)
		if !slices.Equal(got.Permissions, acting) || got.Grants == nil || !slices.Equal(got.Grants, grants) {
			t.Errorf("%s: acting %v, grants %v (present %t)", label, got.Permissions, got.Grants, got.Grants != nil)
		}
	}
	full := []string{"*"}
	onlyRead := []string{"routes:read"}
	check("wildcard", session, full, full)
	check("narrow session", read, onlyRead, onlyRead)
	check("token", tok.Token, onlyRead, nil)
	p.exec(`UPDATE roles SET permissions = '["routes:read"]' WHERE name = 'ana'`)
	check("demoted", session, full, onlyRead)
	p.exec(`UPDATE roles SET permissions = '["routes:write"]' WHERE name = 'ana'`)
	check("disjoint", read, onlyRead, nil)
	p.exec(`UPDATE users SET is_active = false WHERE username = 'ana'`)
	check("inactive", session, full, nil)
}
