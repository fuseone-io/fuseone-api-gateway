// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
)

const planDefinition = `{"name":"orders","endpoint":{"nodes":{"example:80":1}},` +
	`"flows":[{"id":"f1","name":"list","entrypoint":{"uri":"/orders","methods":["GET"]}}]}`

// newAPI creates an API definition and returns its ID.
func newAPI(t *testing.T, x *exchange, admin, slug string) string {
	t.Helper()
	body := map[string]any{"name": slug, "definition": json.RawMessage(planDefinition)}
	api := x.call("PUT", "/apis/by-slug/"+slug, admin, "", body, 201).data(t)
	return api["id"].(string)
}

func etagOf(t *testing.T, r reply) string {
	t.Helper()
	e := r.header.Get("ETag")
	var v struct{ Version int64 }
	var b struct{ Data json.RawMessage }
	if err := json.Unmarshal(r.body, &b); err != nil || json.Unmarshal(b.Data, &v) != nil {
		t.Fatalf("%s", r.body)
	}
	if want := fmt.Sprintf(`"%d"`, v.Version); e != want {
		t.Fatalf("ETag %q, want %q (the version, as a strong tag)", e, want)
	}
	return e
}

func match(etag string) map[string]string { return map[string]string{"If-Match": etag} }

// exercisePlans sends every plans and applications operation, for the
// contract's coverage.
func exercisePlans(t *testing.T, x *exchange, admin string) {
	api := newAPI(t, x, admin, "contract-plans")
	x.call("GET", "/apis/"+uuid.NewString()+"/plans", admin, "", nil, 404)
	x.call("GET", "/apis/"+api+"/plans", admin, "", nil, 200)
	x.call("POST", "/apis/"+api+"/plans", admin, "", `{"name":"gold"}`, 400)
	gold := x.call("POST", "/apis/"+api+"/plans", admin, "", map[string]any{"slug": "gold", "name": "Gold",
		"security": "api_key", "draft": map[string]any{"flows": []any{}}}, 201)
	id := gold.data(t)["id"].(string)
	plan := "/apis/" + api + "/plans/" + id
	x.call("POST", "/apis/"+api+"/plans", admin, "", map[string]any{"slug": "gold", "name": "Again",
		"security": "api_key"}, 409)
	x.call("GET", plan, admin, "", nil, 200)
	x.call("GET", "/apis/"+api+"/plans/"+uuid.NewString(), admin, "", nil, 404)
	x.callWith("PATCH", plan, admin, "", nil, map[string]any{"name": "Gold+"}, 428)
	x.callWith("PATCH", plan, admin, "", match(`"999"`), map[string]any{"name": "Gold+"}, 412)
	e := etagOf(t, x.callWith("PATCH", plan, admin, "", match(etagOf(t, gold)), map[string]any{"name": "Gold+"}, 200))
	rev := x.callWith("POST", plan+"/revisions", admin, "", match(e), nil, 201)
	if r := rev.data(t); r["revision"] != float64(1) {
		t.Fatalf("revision %v", r)
	}
	e = x.call("GET", plan, admin, "", nil, 200).header.Get("ETag")
	x.callWith("POST", plan+"/revisions", admin, "", match(e), nil, 200)
	e = etagOf(t, x.callWith("POST", plan+"/publish", admin, "", match(e), nil, 200))
	x.callWith("DELETE", plan, admin, "", match(e), nil, 409)
	e = etagOf(t, x.callWith("POST", plan+"/deprecate", admin, "", match(e), nil, 200))
	x.callWith("POST", plan+"/close", admin, "", match(e), nil, 200)

	staged := x.call("POST", "/apis/"+api+"/plans", admin, "", map[string]any{"slug": "staged", "name": "Staged",
		"security": "api_key"}, 201)
	x.callWith("DELETE", "/apis/"+api+"/plans/"+staged.data(t)["id"].(string), admin, "",
		match(etagOf(t, staged)), nil, 200)

	bySlug := map[string]any{"name": "Silver", "security": "api_key", "draft": map[string]any{"flows": []any{}}}
	x.call("PUT", "/apis/by-slug/contract-plans/plans/silver", admin, "", bySlug, 201)
	x.call("PUT", "/apis/by-slug/contract-plans/plans/silver", admin, "", bySlug, 200)
	x.call("PUT", "/apis/by-slug/no-such-api/plans/silver", admin, "", bySlug, 404)

	x.call("GET", "/applications", admin, "", nil, 200)
	x.call("POST", "/applications", admin, "", `{"name":"shop"}`, 400)
	app := x.call("POST", "/applications", admin, "", map[string]any{"slug": "contract-shop", "name": "Shop"}, 201)
	x.call("POST", "/applications", admin, "", map[string]any{"slug": "contract-shop", "name": "Shop"}, 409)
	appPath := "/applications/" + app.data(t)["id"].(string)
	x.call("GET", appPath, admin, "", nil, 200)
	x.call("GET", "/applications/"+uuid.NewString(), admin, "", nil, 404)
	x.callWith("PATCH", appPath, admin, "", nil, map[string]any{"name": "Shop 2"}, 428)
	ae := etagOf(t, x.callWith("PATCH", appPath, admin, "", match(etagOf(t, app)), map[string]any{"name": "Shop 2"}, 200))
	x.callWith("POST", appPath+"/archive", admin, "", match(`"1"`), nil, 412)
	x.callWith("POST", appPath+"/archive", admin, "", match(ae), nil, 200)
	appBySlug := map[string]any{"name": "Kiosk"}
	x.call("PUT", "/applications/by-slug/contract-kiosk", admin, "", appBySlug, 201)
	x.call("PUT", "/applications/by-slug/contract-kiosk", admin, "", appBySlug, 200)
}

// Open access, a plan that accepts subscriptions without a decision or
// calls without a subscription, needs its own permission.
func TestOpenAccessNeedsItsOwnPermission(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	_, editor := x.user("editor", "plans:read", "plans:write", "apis:read")
	_, opener := x.user("opener", "plans:read", "plans:write", "plan_open_access:write")
	api := newAPI(t, x, admin, "open-access")
	plans := "/apis/" + api + "/plans"

	x.call("POST", plans, editor, "", map[string]any{"slug": "auto", "name": "Auto", "security": "api_key",
		"validation": "auto"}, 403)
	x.call("PUT", "/apis/by-slug/open-access/plans/auto", editor, "", map[string]any{"name": "Auto",
		"security": "api_key", "validation": "auto"}, 403)
	manual := x.call("POST", plans, editor, "", map[string]any{"slug": "manual", "name": "Manual",
		"security": "api_key"}, 201)
	path := plans + "/" + manual.data(t)["id"].(string)
	x.callWith("PATCH", path, editor, "", match(etagOf(t, manual)), map[string]any{"validation": "auto"}, 403)
	// Another change by the editor is still theirs to make.
	x.callWith("PATCH", path, editor, "", match(etagOf(t, manual)), map[string]any{"name": "Manual 2"}, 200)

	free := x.call("POST", plans, editor, "", map[string]any{"slug": "free", "name": "Free", "security": "keyless"}, 201)
	freePath := plans + "/" + free.data(t)["id"].(string)
	x.callWith("POST", freePath+"/publish", editor, "", match(etagOf(t, free)), nil, 403)
	x.callWith("POST", freePath+"/publish", opener, "", match(etagOf(t, free)), nil, 200)
	x.call("POST", plans, opener, "", map[string]any{"slug": "auto", "name": "Auto", "security": "api_key",
		"validation": "auto"}, 201)

	// Nothing the editor was refused was written.
	got := x.call("GET", path, editor, "", nil, 200).data(t)
	if got["validation"] != "manual" || got["name"] != "Manual 2" {
		t.Fatalf("plan %v", got)
	}
}

// A plan is read and written through its own API only.
func TestAPlanBelongsToItsAPI(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	a := newAPI(t, x, admin, "plan-owner")
	b := newAPI(t, x, admin, "plan-other")
	p := x.call("POST", "/apis/"+a+"/plans", admin, "", map[string]any{"slug": "gold", "name": "Gold",
		"security": "api_key"}, 201)
	id := p.data(t)["id"].(string)
	other := "/apis/" + b + "/plans/" + id
	x.call("GET", other, admin, "", nil, 404)
	x.callWith("PATCH", other, admin, "", match(etagOf(t, p)), map[string]any{"name": "X"}, 404)
	x.callWith("POST", other+"/publish", admin, "", match(etagOf(t, p)), nil, 404)
	x.callWith("DELETE", other, admin, "", match(etagOf(t, p)), nil, 404)
	if got := x.call("GET", "/apis/"+a+"/plans/"+id, admin, "", nil, 200).data(t); got["name"] != "Gold" {
		t.Fatalf("plan %v", got)
	}
}

// An application belongs to whoever creates it.
func TestAnApplicationBelongsToItsCreator(t *testing.T) {
	x := newExchange(t)
	me, tok := x.user("app-owner", "applications:read", "applications:write")
	a := x.call("POST", "/applications", tok, "", map[string]any{"slug": "mine-" + uuid.NewString()[:8],
		"name": "Mine", "owner_id": uuid.NewString()}, 201).data(t)
	if a["owner_id"] != me.String() || a["owner_kind"] != "person" {
		t.Fatalf("application %v, want owned by %s", a, me)
	}
}

// auditCount counts the audit entries of a resource and action, once the
// entries of a later marker write are in: entries are written apart.
func auditCount(t *testing.T, x *exchange, resource, action string) int {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		if err := x.pool.QueryRow(ctx, `SELECT COUNT(*) FROM audit_logs WHERE resource_id = $1 AND action = $2 AND status = 'success'`,
			resource, action).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 || time.Now().After(deadline) {
			time.Sleep(200 * time.Millisecond)
			if err := x.pool.QueryRow(ctx, `SELECT COUNT(*) FROM audit_logs WHERE resource_id = $1 AND action = $2 AND status = 'success'`,
				resource, action).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A PUT by slug that matches changes nothing: no version, no audit entry.
func TestAPutBySlugThatMatchesChangesNothing(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	newAPI(t, x, admin, "converge")
	body := map[string]any{"name": "Gold", "security": "api_key", "characteristics": []string{"fast"},
		"draft": map[string]any{"flows": []any{}}}
	first := x.call("PUT", "/apis/by-slug/converge/plans/gold", admin, "", body, 201)
	again := x.call("PUT", "/apis/by-slug/converge/plans/gold", admin, "", body, 200)
	if etagOf(t, first) != etagOf(t, again) || first.data(t)["updated_at"] != again.data(t)["updated_at"] {
		t.Fatalf("a repeat changed the plan: %s then %s", first.body, again.body)
	}
	id := first.data(t)["id"].(string)
	x.call("PUT", "/apis/by-slug/converge/plans/gold", admin, "", map[string]any{"name": "Gold",
		"security": "keyless"}, 409)
	x.callWith("PUT", "/apis/by-slug/converge/plans/gold", admin, "", match(`"999"`), body, 412)
	if n := auditCount(t, x, id, "plan.update"); n != 0 {
		t.Fatalf("%d update entries for repeats", n)
	}
	changed := map[string]any{"name": "Gold", "security": "api_key", "characteristics": []string{"faster"}}
	x.call("PUT", "/apis/by-slug/converge/plans/gold", admin, "", changed, 200)
	if n := auditCount(t, x, id, "plan.update"); n != 1 {
		t.Fatalf("%d update entries, want 1", n)
	}

	app := map[string]any{"name": "Shop", "description": "d"}
	a1 := x.call("PUT", "/applications/by-slug/converge-shop", admin, "", app, 201)
	a2 := x.call("PUT", "/applications/by-slug/converge-shop", admin, "", app, 200)
	if etagOf(t, a1) != etagOf(t, a2) {
		t.Fatalf("a repeat changed the application: %s then %s", a1.body, a2.body)
	}
	if n := auditCount(t, x, a1.data(t)["id"].(string), "application.update"); n != 0 {
		t.Fatalf("%d update entries for a repeat", n)
	}
}

// A published plan's draft, changed by PUT, is made a revision: what
// automation sends is what the next deployment serves.
func TestAPutBySlugRevisesAPublishedPlan(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	api := newAPI(t, x, admin, "revise")
	body := map[string]any{"name": "Gold", "security": "api_key", "draft": map[string]any{"flows": []any{}}}
	p := x.call("PUT", "/apis/by-slug/revise/plans/gold", admin, "", body, 201)
	if p.data(t)["latest_revision"] != nil {
		t.Fatalf("a staging plan got a revision: %s", p.body)
	}
	path := "/apis/" + api + "/plans/" + p.data(t)["id"].(string)
	pub := x.callWith("POST", path+"/publish", admin, "", match(etagOf(t, p)), nil, 200)
	if pub.data(t)["latest_revision"] != float64(1) {
		t.Fatalf("publish made no revision: %s", pub.body)
	}
	body["draft"] = map[string]any{"filter": map[string]any{"mode": "allow",
		"rules": []any{map[string]any{"id": "r1", "methods": []string{"GET"}, "paths": []string{"/orders"}}}}, "flows": []any{}}
	got := x.call("PUT", "/apis/by-slug/revise/plans/gold", admin, "", body, 200).data(t)
	if got["latest_revision"] != float64(2) {
		t.Fatalf("latest_revision %v, want 2", got["latest_revision"])
	}
}

// Closing a plan or archiving an application records, in the audit log,
// how much access it ended: never a key or what is kept of one.
func TestEndingAccessIsAuditedWithoutSecrets(t *testing.T) {
	x := newExchange(t)
	adminID, admin := x.user("admin", "*")
	api := newAPI(t, x, admin, "ending")
	p := x.call("POST", "/apis/"+api+"/plans", admin, "", map[string]any{"slug": "gold", "name": "Gold",
		"security": "api_key"}, 201)
	path := "/apis/" + api + "/plans/" + p.data(t)["id"].(string)
	x.callWith("POST", path+"/publish", admin, "", match(etagOf(t, p)), nil, 200)
	app := x.call("POST", "/applications", admin, "", map[string]any{"slug": "ending-app", "name": "App"}, 201)

	svc := service.NewPlanService(repository.NewPlanRepository(x.pool))
	ctx := context.Background()
	planID := uuid.MustParse(p.data(t)["id"].(string))
	appID := uuid.MustParse(app.data(t)["id"].(string))
	sub, err := svc.RequestSubscription(ctx, adminID, service.SubscriptionRequest{Plan: planID,
		Application: appID, Environment: x.env})
	if err != nil {
		t.Fatal(err)
	}
	if sub, err = svc.DecideSubscription(ctx, adminID, sub.ID, sub.Version, service.SubscriptionApprove); err != nil {
		t.Fatal(err)
	}
	issued, err := svc.IssueKey(ctx, adminID, sub.ID, sub.Version, service.PlanKeyOptions{})
	if err != nil {
		t.Fatal(err)
	}

	cur := x.call("GET", path, admin, "", nil, 200)
	x.callWith("POST", path+"/close", admin, "", match(etagOf(t, cur)), nil, 200)
	if n := auditCount(t, x, planID.String(), "plan.close"); n != 1 {
		t.Fatalf("%d close entries", n)
	}
	var details, all string
	if err := x.pool.QueryRow(ctx, `SELECT details::text FROM audit_logs WHERE resource_id = $1
		AND action = 'plan.close'`, planID.String()).Scan(&details); err != nil {
		t.Fatal(err)
	}
	var d struct {
		ClosedSubscriptions int `json:"closed_subscriptions"`
		RevokedKeys         int `json:"revoked_keys"`
	}
	if err := json.Unmarshal([]byte(details), &d); err != nil || d.ClosedSubscriptions != 1 || d.RevokedKeys != 1 {
		t.Fatalf("details %s, want 1 subscription closed and 1 key revoked", details)
	}
	if err := x.pool.QueryRow(ctx, `SELECT COALESCE(string_agg(details::text, ' '), '') FROM audit_logs`).Scan(&all); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(all, issued.Token) || strings.Contains(all, service.PlanKeyVerifier(issued.Token)) ||
		strings.Contains(all, "sha256:v1:") {
		t.Fatal("the audit log holds a key or its verifier")
	}

	x.callWith("POST", "/applications/"+appID.String()+"/archive", admin, "", match(etagOf(t, app)), nil, 200)
	if n := auditCount(t, x, appID.String(), "application.archive"); n != 1 {
		t.Fatalf("%d archive entries", n)
	}
}

// If-Match is compared as a strong entity tag: character by character.
// "01" is not the ETag "1", though it names the same number.
func TestIfMatchIsComparedCharacterByCharacter(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	api := newAPI(t, x, admin, "strong-etag")
	p := x.call("POST", "/apis/"+api+"/plans", admin, "", map[string]any{"slug": "gold", "name": "Gold",
		"security": "api_key"}, 201)
	a := x.call("POST", "/applications", admin, "", map[string]any{"slug": "strong-etag-app", "name": "App"}, 201)
	if etagOf(t, p) != `"1"` || etagOf(t, a) != `"1"` {
		t.Fatalf("want version 1: %s %s", p.header.Get("ETag"), a.header.Get("ETag"))
	}
	for _, tag := range []string{`"01"`, `"001"`, `"+1"`, `W/"1"`} {
		x.callWith("PATCH", "/apis/"+api+"/plans/"+p.data(t)["id"].(string), admin, "", match(tag),
			map[string]any{"name": "Gold 2"}, 412)
		x.callWith("PUT", "/apis/by-slug/strong-etag/plans/gold", admin, "", match(tag),
			map[string]any{"name": "Gold 3", "security": "api_key"}, 412)
		x.callWith("PATCH", "/applications/"+a.data(t)["id"].(string), admin, "", match(tag),
			map[string]any{"name": "App 2"}, 412)
		x.callWith("PUT", "/applications/by-slug/strong-etag-app", admin, "", match(tag),
			map[string]any{"name": "App 3"}, 412)
	}
	if got := x.call("GET", "/apis/"+api+"/plans/"+p.data(t)["id"].(string), admin, "", nil, 200); etagOf(t, got) != `"1"` {
		t.Fatalf("the plan changed: %s", got.body)
	}
	if got := x.call("GET", "/applications/"+a.data(t)["id"].(string), admin, "", nil, 200); etagOf(t, got) != `"1"` {
		t.Fatalf("the application changed: %s", got.body)
	}
}
