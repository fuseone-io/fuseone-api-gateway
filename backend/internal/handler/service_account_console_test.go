// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type assignableRole struct {
	ID          uuid.UUID `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Permissions []string  `json:"permissions"`
}

func (p *tokenAPI) assignable(bearer string) []assignableRole {
	p.t.Helper()
	w := p.do("GET", "/api/service-accounts/roles", bearer, nil)
	if w.Code != 200 {
		p.t.Fatalf("assignable roles: %d %s", w.Code, w.Body)
	}
	return tokenData[[]assignableRole](p.t, w)
}

func roleIDs(roles []assignableRole) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(roles))
	for _, r := range roles {
		ids = append(ids, r.ID)
	}
	return ids
}

// A manager without users:read learns the roles they may give a service
// account, and nothing else: those within both the session and their
// current role, read when asked.
func TestAssignableRolesFollowTheManager(t *testing.T) {
	p := newServiceAccountAPI(t)
	manager, session := p.manager("ana", "service_accounts:read", "service_accounts:write", "routes:read", "routes:write")
	within := p.role("routes:read")
	writes := p.role("routes:write")
	beyond := p.role("routes:read", "users:read")
	wildcard := p.role("*")
	empty := p.role()

	roles := p.assignable(session)
	ids := roleIDs(roles)
	for _, want := range []uuid.UUID{within, writes, empty} {
		if !slices.Contains(ids, want) {
			t.Errorf("role %s within the manager is not offered: %v", want, ids)
		}
	}
	for _, refused := range []uuid.UUID{beyond, wildcard} {
		if slices.Contains(ids, refused) {
			t.Errorf("role %s beyond the manager is offered", refused)
		}
	}
	if !slices.IsSortedFunc(roles, func(a, b assignableRole) int { return strings.Compare(a.Name, b.Name) }) {
		t.Errorf("roles not by name: %v", roles)
	}
	for _, r := range roles {
		if r.ID == within && (r.Name == "" || !slices.Equal(r.Permissions, []string{"routes:read"})) {
			t.Errorf("role %+v", r)
		}
	}
	raw := p.do("GET", "/api/service-accounts/roles", session, nil).Body.String()
	for _, field := range []string{"is_system", "created_at", "updated_at"} {
		if strings.Contains(raw, `"`+field+`"`) {
			t.Errorf("the answer carries %s: %s", field, raw)
		}
	}
	p.want("people stay behind users:read", p.do("GET", "/api/users", session, nil), 403)

	// The session still says routes:write; the current role no longer does.
	p.exec(`UPDATE roles SET permissions = '["service_accounts:read","service_accounts:write","routes:read"]'
		WHERE id = (SELECT role_id FROM users WHERE id = $1)`, manager)
	if ids := roleIDs(p.assignable(session)); slices.Contains(ids, writes) || !slices.Contains(ids, within) {
		t.Errorf("after the role narrowed: %v", ids)
	}
	p.exec(`UPDATE roles SET permissions = '["service_accounts:read","routes:read"]'
		WHERE id = (SELECT role_id FROM users WHERE id = $1)`, manager)
	p.want("a manager who lost service_accounts:write", p.do("GET", "/api/service-accounts/roles", session, nil), 403)

	_, reader := p.manager("reader", "service_accounts:read", "routes:read")
	p.want("reading service accounts alone", p.do("GET", "/api/service-accounts/roles", reader, nil), 403)
	p.want("without credentials", p.do("GET", "/api/service-accounts/roles", "", nil), 401)
	_, root := p.manager("root", "*")
	if ids := roleIDs(p.assignable(root)); !slices.Contains(ids, wildcard) || !slices.Contains(ids, beyond) {
		t.Errorf("full access is offered %v", ids)
	}
	personal := p.issue(root, "*")
	p.want("a personal token holding *", p.do("GET", "/api/service-accounts/roles", personal.Token, nil), 403)
	sa := p.createAccount(root, "ci", within)
	tok := p.issueFor(root, sa.ID, "routes:read")
	p.want("a service account's token", p.do("GET", "/api/service-accounts/roles", tok.Token, nil), 403)
}

// A service account shows what its role grants now and who created it,
// to whoever reads service accounts, without users:read.
func TestServiceAccountShowsItsRoleAndCreator(t *testing.T) {
	p := newServiceAccountAPI(t)
	_, session := p.manager("ana", managerPerms...)
	role := p.role("routes:read")
	sa := p.createAccount(session, "ci", role)
	_, reader := p.manager("reader", "service_accounts:read")

	type shown struct {
		RolePermissions   []string `json:"role_permissions"`
		CreatedByUsername *string  `json:"created_by_username"`
	}
	read := func() shown {
		t.Helper()
		return tokenData[shown](t, p.do("GET", "/api/service-accounts/"+sa.ID.String(), reader, nil))
	}
	got := read()
	if !slices.Equal(got.RolePermissions, []string{"routes:read"}) || got.CreatedByUsername == nil || *got.CreatedByUsername != "ana" {
		t.Fatalf("read %+v", got)
	}
	listed := tokenData[[]shown](t, p.do("GET", "/api/service-accounts", reader, nil))
	if len(listed) != 1 || !slices.Equal(listed[0].RolePermissions, []string{"routes:read"}) {
		t.Errorf("listed %+v", listed)
	}

	p.exec(`UPDATE roles SET permissions = '["routes:read","routes:write"]' WHERE id = $1`, role)
	if got := read(); !slices.Equal(got.RolePermissions, []string{"routes:read", "routes:write"}) {
		t.Errorf("after the role changed: %v", got.RolePermissions)
	}

	// Its creator deleted, the account names no one.
	var plain uuid.UUID
	if err := p.pool.QueryRow(t.Context(), `INSERT INTO users (username, display_name, role_id)
		VALUES ('plain', 'Plain', $1) RETURNING id`, role).Scan(&plain); err != nil {
		t.Fatal(err)
	}
	p.exec(`UPDATE users SET created_by = $1 WHERE id = $2`, plain, sa.ID)
	if got := read(); got.CreatedByUsername == nil || *got.CreatedByUsername != "plain" {
		t.Errorf("creator %v", got.CreatedByUsername)
	}
	p.exec(`DELETE FROM users WHERE id = $1`, plain)
	w := p.do("GET", "/api/service-accounts/"+sa.ID.String(), reader, nil)
	var raw struct{ Data map[string]json.RawMessage }
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, has := raw.Data["created_by_username"]; has {
		t.Errorf("a deleted creator still named: %s", w.Body)
	}
	if _, has := raw.Data["created_by"]; has {
		t.Errorf("a deleted creator still referenced: %s", w.Body)
	}
}

func TestAssignableRolesAlwaysListPermissions(t *testing.T) {
	p := newServiceAccountAPI(t)
	_, session := p.manager("manager", managerPerms...)
	empty := p.role()
	for _, r := range p.assignable(session) {
		if r.ID == empty {
			if r.Permissions == nil || len(r.Permissions) != 0 {
				t.Error("expected an empty permissions array")
			}
			return
		}
	}
	t.Fatal("empty role missing")
}
