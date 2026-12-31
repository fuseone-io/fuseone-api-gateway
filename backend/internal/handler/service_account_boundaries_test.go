// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
)

func TestOAuthProvisioningReturnsPersonOnFirstSignIn(t *testing.T) {
	f := newAuthFixture(t)
	identity(t, f, "new-subject", "kind@example.test")
	setAutoCreate(t, f)
	for _, attempt := range []string{"first", "returning"} {
		response := f.do(t, http.MethodPost, "/oauth/oidc/callback", f.begin(t, "oidc"))
		var result struct {
			Data struct{ User struct{ Kind string } }
		}
		if response.status != 200 || json.Unmarshal([]byte(response.body), &result) != nil || result.Data.User.Kind != "person" {
			t.Errorf("%s callback: status %d, kind %q, want 200 and person", attempt, response.status, result.Data.User.Kind)
		}
	}
}

// Use a synchronous audit sink to check the number of transitions without
// depending on the order of asynchronous inserts.
func accountAuditAPI(t *testing.T) (*tokenAPI, *fakeAuditor) {
	p := newServiceAccountAPI(t)
	audit := &fakeAuditor{}
	tokens := repository.NewAPITokenRepository(p.pool)
	group := p.r.Group("/probe", middleware.RequireAuthOrToken(tokenTestSecret, tokens, zap.NewNop()))
	RegisterServiceAccountRoutes(group, NewServiceAccountHandler(repository.NewServiceAccountRepository(p.pool), tokens, audit, zap.NewNop()))
	return p, audit
}

func TestServiceAccountPatchRequiresAnEditableField(t *testing.T) {
	p, audit := accountAuditAPI(t)
	_, session := p.manager("manager", managerPerms...)
	a := p.createAccount(session, "pipeline", p.role("routes:read"))
	path := "/probe/service-accounts/" + a.ID.String()
	p.exec("UPDATE users SET updated_at=created_at WHERE id=$1", a.ID)
	for _, body := range []map[string]any{{}, {"is_active": false}, {"username": "other"}, {"description": nil}} {
		p.want("no editable field", p.do("PATCH", path, session, body), 400)
	}
	var changed bool
	if err := p.pool.QueryRow(context.Background(), "SELECT updated_at<>created_at FROM users WHERE id=$1", a.ID).Scan(&changed); err != nil {
		t.Fatal(err)
	}
	if changed || len(audit.actions) != 0 {
		t.Errorf("empty edits changed timestamp=%v, audit=%v", changed, audit.actions)
	}
	p.want("explicit empty description clears the field", p.do("PATCH", path, session, map[string]string{"description": ""}), 200)
}

func TestServiceAccountRetirementIsOneTransition(t *testing.T) {
	p, audit := accountAuditAPI(t)
	_, one := p.manager("one", managerPerms...)
	_, two := p.manager("two", managerPerms...)
	a := p.createAccount(one, "pipeline", p.role("routes:read"))
	path := "/probe/service-accounts/" + a.ID.String()
	first := p.do("DELETE", path, one, nil)
	p.want("retirement", first, 200)
	second := p.do("DELETE", path, two, nil)
	p.want("retry", second, 200)
	if first.Body.String() != second.Body.String() {
		t.Error("retry changed the result")
	}
	if len(audit.actions) != 1 || audit.actions[0] != "retire" {
		t.Errorf("one transition should record one retirement, got %v", audit.actions)
	}
}

func TestServiceAccountEditAfterConcurrentRoleChange(t *testing.T) {
	p := newServiceAccountAPI(t)
	_, session := p.manager("manager", managerPerms...)
	a := p.createAccount(session, "pipeline", p.role("routes:read"))
	role := p.role("routes:write")
	path := "/api/service-accounts/" + a.ID.String()
	w := p.whileHeld(func(tx pgx.Tx) {
		p.exec1(tx, "UPDATE users SET role_id=$2 WHERE id=$1", a.ID, role)
	}, func() *httptest.ResponseRecorder {
		return p.do("PATCH", path, session, map[string]string{"description": "updated"})
	})
	p.want("edit after reassignment", w, 200)
	got := tokenData[serviceAccountAnswer](t, p.do("GET", path, session, nil))
	if got.RoleID != role || got.Description != "updated" {
		t.Errorf("reassigned role kept=%v, description=%q", got.RoleID == role, got.Description)
	}
}

func TestServiceAccountRetirementAfterConcurrentRoleChange(t *testing.T) {
	p := newServiceAccountAPI(t)
	_, session := p.manager("manager", managerPerms...)
	a := p.createAccount(session, "pipeline", p.role("routes:read"))
	role := p.role("routes:write")
	path := "/api/service-accounts/" + a.ID.String()
	w := p.whileHeld(func(tx pgx.Tx) {
		p.exec1(tx, "UPDATE users SET role_id=$2 WHERE id=$1", a.ID, role)
	}, func() *httptest.ResponseRecorder {
		return p.do("DELETE", path, session, nil)
	})
	p.want("retire after reassignment", w, 200)
	got := tokenData[serviceAccountAnswer](t, p.do("GET", path, session, nil))
	if got.RoleID != role || got.Status != "retired" {
		t.Errorf("reassigned role kept=%v, status=%q", got.RoleID == role, got.Status)
	}
}

func TestServiceAccountReactivationReadsTheNewRole(t *testing.T) {
	p := newServiceAccountAPI(t)
	_, session := p.manager("manager", managerPerms...)
	a := p.createAccount(session, "pipeline", p.role("routes:read"))
	path := "/api/service-accounts/" + a.ID.String()
	p.want("suspend", p.do("PATCH", path, session, map[string]string{"status": "suspended"}), 200)
	role := p.role("upstreams:write")
	w := p.whileHeld(func(tx pgx.Tx) {
		p.exec1(tx, "UPDATE users SET role_id=$2 WHERE id=$1", a.ID, role)
	}, func() *httptest.ResponseRecorder {
		return p.do("PATCH", path, session, map[string]string{"status": "active"})
	})
	p.want("new role exceeds manager authority", w, 403)
	got := tokenData[serviceAccountAnswer](t, p.do("GET", path, session, nil))
	if got.RoleID != role || got.Status != "suspended" {
		t.Errorf("reassigned role kept=%v, status=%q", got.RoleID == role, got.Status)
	}
}
