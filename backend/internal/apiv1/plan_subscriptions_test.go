// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// published makes an API with a published api_key plan (validation
// manual) and an active application. Returns the plan and application IDs.
func published(t *testing.T, x *exchange, admin, slug string) (api, plan, app string) {
	t.Helper()
	api = newAPI(t, x, admin, slug)
	p := x.call("POST", "/apis/"+api+"/plans", admin, "", map[string]any{"slug": "gold", "name": "Gold",
		"security": "api_key"}, 201)
	plan = p.data(t)["id"].(string)
	x.callWith("POST", "/apis/"+api+"/plans/"+plan+"/publish", admin, "", match(etagOf(t, p)), nil, 200)
	a := x.call("POST", "/applications", admin, "", map[string]any{"slug": slug + "-app", "name": "App"}, 201)
	return api, plan, a.data(t)["id"].(string)
}

var planToken = regexp.MustCompile(`^fo_pk_[A-Za-z0-9_-]{43}$`)

// exerciseSubscriptions sends every subscription and key operation, for
// the contract's coverage.
func exerciseSubscriptions(t *testing.T, x *exchange, admin string) {
	env := x.env.String()
	_, plan, app := published(t, x, admin, "contract-subs")
	x.call("GET", "/plan-subscriptions", admin, "", nil, 400)
	x.call("GET", "/plan-subscriptions", admin, env, nil, 200)
	x.call("POST", "/plan-subscriptions", admin, env, map[string]any{"plan_id": plan}, 400)
	sub := x.call("POST", "/plan-subscriptions", admin, env, map[string]any{"plan_id": plan, "application_id": app}, 201)
	x.call("POST", "/plan-subscriptions", admin, env, map[string]any{"plan_id": plan, "application_id": app}, 409)
	path := "/plan-subscriptions/" + sub.data(t)["id"].(string)
	x.call("GET", path, admin, env, nil, 200)
	x.call("GET", "/plan-subscriptions/"+uuid.NewString(), admin, env, nil, 404)
	x.callWith("POST", path+"/approve", admin, env, nil, nil, 428)
	e := etagOf(t, x.callWith("POST", path+"/approve", admin, env, match(etagOf(t, sub)), nil, 200))
	x.callWith("POST", path+"/approve", admin, env, match(e), nil, 409)
	x.call("GET", path+"/keys", admin, env, nil, 200)
	issued := x.callWith("POST", path+"/keys", admin, env, match(e), map[string]any{}, 201)
	e = issued.header.Get("ETag")
	x.callWith("POST", path+"/keys", admin, env, match(e), map[string]any{}, 409)
	x.callWith("POST", path+"/keys", admin, env, match(`"1"`), map[string]any{"rotate": true}, 412)
	rotated := x.callWith("POST", path+"/keys", admin, env, match(e), map[string]any{"rotate": true, "grace_seconds": 0}, 201)
	e = rotated.header.Get("ETag")
	key := rotated.data(t)["key"].(map[string]any)["id"].(string)
	x.call("POST", "/plan-keys/"+key+"/revoke", admin, env, map[string]any{"reason": "contract"}, 200)
	x.call("POST", "/plan-keys/"+uuid.NewString()+"/revoke", admin, env, map[string]any{}, 404)
	cur := x.call("GET", path, admin, env, nil, 200)
	e = etagOf(t, x.callWith("POST", path+"/pause", admin, env, match(etagOf(t, cur)), nil, 200))
	e = etagOf(t, x.callWith("POST", path+"/resume", admin, env, match(e), nil, 200))
	x.callWith("POST", path+"/close", admin, env, match(e), nil, 200)

	other := x.call("POST", "/applications", admin, "", map[string]any{"slug": "contract-subs-b", "name": "B"}, 201)
	pending := x.call("POST", "/plan-subscriptions", admin, env, map[string]any{"plan_id": plan,
		"application_id": other.data(t)["id"].(string)}, 201)
	x.callWith("POST", "/plan-subscriptions/"+pending.data(t)["id"].(string)+"/reject", admin, env,
		match(etagOf(t, pending)), nil, 200)
}

// Every subscription and key operation needs its environment, and finds
// nothing of another one.
func TestSubscriptionsAreBoundToTheirEnvironment(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	env := x.env.String()
	other := testdb.Env(t, x.pool, "contract-other").String()
	_, plan, app := published(t, x, admin, "env-bound")
	sub := x.call("POST", "/plan-subscriptions", admin, env, map[string]any{"plan_id": plan, "application_id": app}, 201)
	id := sub.data(t)["id"].(string)
	path := "/plan-subscriptions/" + id
	e := etagOf(t, x.callWith("POST", path+"/approve", admin, env, match(etagOf(t, sub)), nil, 200))
	issued := x.callWith("POST", path+"/keys", admin, env, match(e), map[string]any{}, 201)
	key := issued.data(t)["key"].(map[string]any)["id"].(string)
	e = issued.header.Get("ETag")

	for _, op := range []struct{ method, path string }{
		{"GET", "/plan-subscriptions"}, {"POST", "/plan-subscriptions"}, {"GET", path},
		{"POST", path + "/pause"}, {"POST", path + "/close"}, {"GET", path + "/keys"},
		{"POST", path + "/keys"}, {"POST", "/plan-keys/" + key + "/revoke"},
	} {
		x.callWith(op.method, op.path, admin, "", match(e), map[string]any{"plan_id": plan, "application_id": app}, 400)
	}
	// In another environment, the subscription and its key are not there.
	for _, op := range []struct{ method, path string }{
		{"GET", path}, {"POST", path + "/pause"}, {"POST", path + "/close"}, {"GET", path + "/keys"},
		{"POST", path + "/keys"}, {"POST", "/plan-keys/" + key + "/revoke"},
	} {
		x.callWith(op.method, op.path, admin, other, match(e), map[string]any{}, 404)
	}
	list := x.call("GET", "/plan-subscriptions", admin, other, nil, 200)
	if strings.Contains(string(list.body), id) {
		t.Fatalf("another environment lists the subscription: %s", list.body)
	}
	// Nothing changed: accepted, with its key valid.
	if got := x.call("GET", path, admin, env, nil, 200).data(t); got["status"] != "accepted" || got["version"] != sub.data(t)["version"].(float64)+2 {
		t.Fatalf("subscription %v", got)
	}
	keys := x.call("GET", path+"/keys", admin, env, nil, 200)
	if strings.Contains(string(keys.body), `"revoked_at":"`) {
		t.Fatalf("the key was revoked: %s", keys.body)
	}
}

// A key is shown once, not cached; what is read of it later cannot be used.
func TestAKeyIsShownOnceAndNeverKept(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	env := x.env.String()
	_, plan, app := published(t, x, admin, "shown-once")
	sub := x.call("POST", "/plan-subscriptions", admin, env, map[string]any{"plan_id": plan, "application_id": app}, 201)
	path := "/plan-subscriptions/" + sub.data(t)["id"].(string)
	e := etagOf(t, x.callWith("POST", path+"/approve", admin, env, match(etagOf(t, sub)), nil, 200))
	issued := x.callWith("POST", path+"/keys", admin, env, match(e), map[string]any{}, 201)
	if cc := issued.header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control %q, want no-store", cc)
	}
	token, _ := issued.data(t)["token"].(string)
	if !planToken.MatchString(token) {
		t.Fatalf("token %q", token)
	}
	// The same If-Match again: no second key, no token.
	again := x.callWith("POST", path+"/keys", admin, env, match(e), map[string]any{}, 412)
	if strings.Contains(string(again.body), "fo_pk_") {
		t.Fatal("a repeated issuance answered a token")
	}
	keys := x.call("GET", path+"/keys", admin, env, nil, 200)
	verifier := service.PlanKeyVerifier(token)
	for _, s := range []string{token, verifier, verifier[len("sha256:v1:"):], "sha256:v1:"} {
		if strings.Contains(string(keys.body), s) {
			t.Fatalf("the key metadata hold %q", s)
		}
	}
	var list struct{ Data []map[string]any }
	if err := json.Unmarshal(keys.body, &list); err != nil || len(list.Data) != 1 {
		t.Fatalf("%s", keys.body)
	}
	if hint, _ := list.Data[0]["hint"].(string); hint != token[len(token)-4:] {
		t.Fatalf("hint %q", hint)
	}
}

// The audit log records subscriptions and keys, the access a close ended,
// and never a key or what verifies one.
func TestSubscriptionAuditHoldsNoSecret(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	env := x.env.String()
	_, plan, app := published(t, x, admin, "sub-audit")
	sub := x.call("POST", "/plan-subscriptions", admin, env, map[string]any{"plan_id": plan, "application_id": app}, 201)
	id := sub.data(t)["id"].(string)
	path := "/plan-subscriptions/" + id
	e := etagOf(t, x.callWith("POST", path+"/approve", admin, env, match(etagOf(t, sub)), nil, 200))
	first := x.callWith("POST", path+"/keys", admin, env, match(e), map[string]any{}, 201)
	second := x.callWith("POST", path+"/keys", admin, env, match(first.header.Get("ETag")), map[string]any{"rotate": true}, 201)
	cur := x.call("GET", path, admin, env, nil, 200)
	x.callWith("POST", path+"/close", admin, env, match(etagOf(t, cur)), nil, 200)

	if n := auditCount(t, x, id, "subscription.close"); n != 1 {
		t.Fatalf("%d close entries", n)
	}
	ctx := context.Background()
	var closed string
	if err := x.pool.QueryRow(ctx, `SELECT details::text FROM audit_logs WHERE resource_id = $1
		AND action = 'subscription.close'`, id).Scan(&closed); err != nil {
		t.Fatal(err)
	}
	var d service.AccessEnded
	if err := json.Unmarshal([]byte(closed), &d); err != nil || d.RevokedKeys != 2 {
		t.Fatalf("close details %s, want 2 keys revoked", closed)
	}
	if n := auditCount(t, x, id, "plan_key.issue"); n != 2 {
		t.Fatalf("%d issue entries", n)
	}
	var all string
	if err := x.pool.QueryRow(ctx, `SELECT COALESCE(string_agg(details::text || ' ' || COALESCE(error_message, ''), ' '), '')
		FROM audit_logs`).Scan(&all); err != nil {
		t.Fatal(err)
	}
	for _, r := range []reply{first, second} {
		token := r.data(t)["token"].(string)
		if strings.Contains(all, token) || strings.Contains(all, service.PlanKeyVerifier(token)) {
			t.Fatal("the audit log holds a key or its verifier")
		}
	}
	if strings.Contains(all, "sha256:v1:") || strings.Contains(all, "fo_pk_") {
		t.Fatal("the audit log holds a key or a verifier")
	}
}

// A deployment that would bypass the plans of an adhered API is refused
// with 409, and says why.
func TestADeploymentThePlansRefuseIsAConflict(t *testing.T) {
	x := newExchange(t)
	adminID, admin := x.user("admin", "*")
	env := x.env.String()
	api := newAPI(t, x, admin, "adhered-deploy")
	ctx := context.Background()
	envs := repository.NewEnvironmentRepository(x.pool)
	registry := service.NewAPISIXClientRegistry(envs, zap.NewNop())
	registry.SetStore(repository.NewGatewayConfigRepository(x.pool))
	svc := service.NewApiDefinitionService(repository.NewApiDefinitionRepository(x.pool),
		repository.NewApiDeploymentRepository(x.pool), registry, nil, zap.NewNop())
	plans := service.NewPlanService(repository.NewPlanRepository(x.pool))
	if err := plans.AcceptOfflineWindow(ctx, adminID, x.env, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Adhere(ctx, uuid.MustParse(api), x.env, &adminID); err != nil {
		t.Fatal(err)
	}
	withAuth := `{"name":"orders","endpoint":{"nodes":{"example:80":1}},"flows":[{"id":"f1","name":"list",` +
		`"entrypoint":{"uri":"/orders","methods":["GET"]},"policies":[{"id":"p1","name":"key-auth","enabled":true,"config":{}}]}]}`
	x.call("PUT", "/apis/"+api, admin, "", map[string]any{"name": "adhered-deploy",
		"definition": json.RawMessage(withAuth)}, 200)
	r := x.call("POST", "/apis/"+api+"/deploy", admin, env, nil, 409)
	var b struct {
		Error struct {
			Code    string
			Details []map[string]string
		}
	}
	if err := json.Unmarshal(r.body, &b); err != nil || b.Error.Code != "ADHESION_REFUSED" || len(b.Error.Details) == 0 {
		t.Fatalf("%s", r.body)
	}
	if b.Error.Details[0]["code"] != service.BlockCompetingAuth {
		t.Fatalf("blockers %v", b.Error.Details)
	}
}
