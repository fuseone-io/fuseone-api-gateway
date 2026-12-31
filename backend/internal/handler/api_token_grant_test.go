// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// The grant is a ceiling. A later change to the owner must never turn a
// concrete permission into a wildcard that was not held at issuance.
func TestAPITokenGrantRequiresTheOwnersWildcard(t *testing.T) {
	p := newTokenAPI(t)
	admin := p.user("issuer", "*")
	robot := p.user("worker", "routes:read")
	for _, perms := range [][]string{{"*"}, {"routes:read", "*"}} {
		body := request(perms, 1)
		body["owner_id"] = robot
		w := p.do("POST", "/api/api-tokens", p.session(admin, "issuer", "*"), body)
		if w.Code != http.StatusForbidden || p.tokenCount() != 0 {
			t.Fatalf("owner holds only routes:read, got %d and %d rows, want 403 and none", w.Code, p.tokenCount())
		}
	}
}

func TestAPITokenGrantChecksTheIssuerAtCreation(t *testing.T) {
	for _, tc := range []struct{ name, change string }{
		{"disabled", "UPDATE users SET is_active=false WHERE username='issuer'"},
		{"lost delegation", "UPDATE roles SET permissions='[\"routes:read\"]' WHERE name='issuer'"},
		{"lost requested permission", "UPDATE roles SET permissions='[\"users:write\"]' WHERE name='issuer'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTokenAPI(t)
			issuer := p.user("issuer", "routes:read", "users:write")
			s := p.session(issuer, "issuer", "routes:read", "users:write")
			body := request([]string{"routes:read"}, 1)
			body["owner_id"] = p.user("worker", "routes:read")
			p.exec(tc.change)
			w := p.do("POST", "/api/api-tokens", s, body)
			if w.Code != http.StatusForbidden || p.tokenCount() != 0 {
				t.Fatalf("old session, got %d and %d rows, want 403 and none", w.Code, p.tokenCount())
			}
		})
	}
}

func TestAPITokenGrantWaitsForAccountChanges(t *testing.T) {
	for _, tc := range []struct {
		name, change string
		issuer       bool
		want         int
	}{
		{"owner disabled", "UPDATE users SET is_active=false WHERE id=$1", false, http.StatusBadRequest},
		{"owner reassigned", "UPDATE users SET role_id=(SELECT id FROM roles WHERE name='other') WHERE id=$1", false, http.StatusForbidden},
		{"issuer role edited", "UPDATE roles SET permissions='[]' WHERE id=(SELECT role_id FROM users WHERE id=$1)", true, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTokenAPI(t)
			issuer := p.user("issuer", "*")
			p.user("other", "users:read")
			owner := p.user("worker", "routes:read")
			s := p.session(issuer, "issuer", "*")
			body := request([]string{"routes:read"}, 1)
			body["owner_id"] = owner
			locked := owner
			if tc.issuer {
				locked = issuer
			}
			status := whileAccountChanges(t, p.pool, locked, []string{tc.change}, func() int {
				return p.do("POST", "/api/api-tokens", s, body).Code
			})
			if status != tc.want || p.tokenCount() != 0 {
				t.Fatalf("got %d and %d rows, want %d and none", status, p.tokenCount(), tc.want)
			}
		})
	}
}

func TestAPITokenGrantKeepsBothCeilings(t *testing.T) {
	p := newTokenAPI(t)
	issuer := p.user("issuer", "*")
	owner := p.user("worker", "routes:read")
	body := request([]string{"routes:read"}, 1)
	body["owner_id"] = owner
	// A wider current role must not widen a more limited session.
	if w := p.do("POST", "/api/api-tokens", p.session(issuer, "issuer", "users:write"), body); w.Code != 403 {
		t.Fatalf("session lacks permission, got %d", w.Code)
	}
	w := p.do("POST", "/api/api-tokens", p.session(issuer, "issuer", "*"), body)
	if w.Code != 201 || p.tokenCount() != 1 {
		t.Fatalf("valid delegation, got %d and %d rows", w.Code, p.tokenCount())
	}
	token := tokenData[tokenAnswer](t, w)
	p.exec("UPDATE roles SET permissions='[\"*\"]' WHERE name='worker'")
	if got := p.do("GET", "/api/probe/routes", token.Token, nil).Code; got != 403 {
		t.Fatalf("token after owner promotion, got %d, want 403", got)
	}
}

func TestAPITokenRevokingAnotherTokenRequiresWrite(t *testing.T) {
	p := newTokenAPI(t)
	u := p.user("operator", "*")
	s := p.session(u, "operator", "*")
	reader := p.issue(s, "routes:read")
	target := p.issue(s, "users:read")
	revoke := func(id uuid.UUID, bearer string) int {
		return p.do("DELETE", "/api/api-tokens/"+id.String(), bearer, nil).Code
	}
	if got := revoke(target.ID, reader.Token); got != http.StatusNotFound {
		t.Fatalf("reader revoking a different token of this account, got %d, want 404", got)
	}
	if got := p.do("GET", "/api/probe/users", target.Token, nil).Code; got != 200 {
		t.Fatalf("target after refused revocation, got %d", got)
	}
	manager := p.issue(s, "users:write")
	if got := revoke(target.ID, manager.Token); got != 200 {
		t.Fatalf("revoking with users:write, got %d", got)
	}
	if got := revoke(reader.ID, reader.Token); got != 200 {
		t.Fatalf("self-revocation, got %d", got)
	}
}
