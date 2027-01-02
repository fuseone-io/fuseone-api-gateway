// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// apiAt creates an API definition whose one flow serves uri.
func apiAt(t *testing.T, x *exchange, admin, slug, uri string) string {
	t.Helper()
	def := `{"name":"` + slug + `","endpoint":{"nodes":{"example:80":1}},` +
		`"flows":[{"id":"f1","name":"list","entrypoint":{"uri":"` + uri + `","methods":["GET"]}}]}`
	body := map[string]any{"name": slug, "definition": json.RawMessage(def)}
	return x.call("PUT", "/apis/by-slug/"+slug, admin, "", body, 201).data(t)["id"].(string)
}

// errorCode is the code of an error reply.
func errorCode(t *testing.T, r reply) string {
	t.Helper()
	var b struct{ Error struct{ Code string } }
	if err := json.Unmarshal(r.body, &b); err != nil {
		t.Fatalf("%s", r.body)
	}
	return b.Error.Code
}

// exerciseAdhesion sends both adhesion operations, for the contract's
// coverage.
func exerciseAdhesion(t *testing.T, x *exchange, admin string) {
	env := x.env.String()
	api := apiAt(t, x, admin, "contract-adhesion", "/contract-adhesion")
	path := "/apis/" + api + "/adhesion"
	x.call("GET", path, admin, "", nil, 400)
	x.call("GET", "/apis/"+uuid.NewString()+"/adhesion", admin, env, nil, 404)
	x.call("GET", path, admin, env, nil, 200)
	x.call("POST", path, admin, env, map[string]any{"offline_window_seconds": 10, "unlisted_nodes_retired": true}, 400)
	x.call("POST", "/apis/"+uuid.NewString()+"/adhesion", admin, env, map[string]any{"unlisted_nodes_retired": true}, 404)
	x.call("POST", path, admin, env, map[string]any{}, 409)
	x.call("POST", path, admin, env, map[string]any{"offline_window_seconds": 900, "unlisted_nodes_retired": true}, 200)
}

// The first adhesion in an environment is an activation: it needs its own
// permission, the offline window and the operator's confirmation, and it
// is audited as such. Later adhesions there need only apis:write.
func TestTheFirstAdhesionIsTheOperatorsToConfirm(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	_, editor := x.user("editor", "apis:read", "apis:write", "plans:read", "plans:write")
	env := x.env.String()
	first := apiAt(t, x, admin, "activation-first", "/first")
	path := "/apis/" + first + "/adhesion"

	st := x.call("GET", path, editor, env, nil, 200).data(t)
	if st["state"] != repository.AdhesionNone {
		t.Fatalf("before: %v", st)
	}
	envInfo, _ := st["environment"].(map[string]any)
	if envInfo == nil || envInfo["adhered_apis"] != float64(0) || envInfo["offline_window_accepted"] != false {
		t.Fatalf("environment before: %v", st["environment"])
	}

	confirm := map[string]any{"unlisted_nodes_retired": true}
	if r := x.call("POST", path, editor, env, confirm, 403); errorCode(t, r) != "FORBIDDEN" {
		t.Fatalf("%s", r.body)
	}
	if r := x.call("POST", path, admin, env, map[string]any{"offline_window_seconds": 900}, 409); errorCode(t, r) != "ACTIVATION_UNCONFIRMED" {
		t.Fatalf("%s", r.body)
	}
	if r := x.call("POST", path, admin, env, confirm, 409); errorCode(t, r) != "ADHESION_REFUSED" {
		t.Fatalf("without the window: %s", r.body)
	}
	// Setting the window is an activation's too.
	if r := x.call("POST", path, editor, env, map[string]any{"offline_window_seconds": 900, "unlisted_nodes_retired": true}, 403); errorCode(t, r) != "FORBIDDEN" {
		t.Fatalf("%s", r.body)
	}

	done := x.call("POST", path, admin, env, map[string]any{"offline_window_seconds": 900, "unlisted_nodes_retired": true}, 200).data(t)
	if done["activated"] != true || done["state"] != repository.AdhesionTransition {
		t.Fatalf("activation: %v", done)
	}
	if auditCount(t, x, first, "api.adhere") != 1 || auditCount(t, x, env, "plans.offline_window") != 1 {
		t.Fatal("activation not audited")
	}
	var details string
	if err := x.pool.QueryRow(context.Background(), `SELECT details FROM audit_logs
		WHERE resource_id = $1 AND action = 'api.adhere' AND status = 'success'`, first).Scan(&details); err != nil {
		t.Fatal(err)
	}
	var d map[string]any
	if err := json.Unmarshal([]byte(details), &d); err != nil || d["activation"] != true ||
		d["unlisted_nodes_retired"] != true || d["environment_id"] != env {
		t.Fatalf("details %s", details)
	}

	// A later adhesion is the editor's to make, without confirming.
	second := apiAt(t, x, admin, "activation-second", "/second")
	later := x.call("POST", "/apis/"+second+"/adhesion", editor, env, map[string]any{}, 200).data(t)
	if later["activated"] != false {
		t.Fatalf("later: %v", later)
	}
	after := x.call("GET", path, editor, env, nil, 200).data(t)
	envInfo, _ = after["environment"].(map[string]any)
	if envInfo["adhered_apis"] != float64(2) || envInfo["offline_window_accepted"] != true ||
		envInfo["offline_window_seconds"] != float64(900) {
		t.Fatalf("environment after: %v", after["environment"])
	}
}

// A refusal of the adhesion lists its blockers, as a deployment's does.
func TestARefusedAdhesionListsItsBlockers(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	env := x.env.String()
	api := apiAt(t, x, admin, "adhesion-blocked", "/blocked")
	withAuth := `{"name":"adhesion-blocked","endpoint":{"nodes":{"example:80":1}},"flows":[{"id":"f1","name":"list",` +
		`"entrypoint":{"uri":"/blocked","methods":["GET"]},"policies":[{"id":"p1","name":"key-auth","enabled":true,"config":{}}]}]}`
	x.call("PUT", "/apis/"+api, admin, "", map[string]any{"name": "adhesion-blocked",
		"definition": json.RawMessage(withAuth)}, 200)
	r := x.call("POST", "/apis/"+api+"/adhesion", admin, env,
		map[string]any{"offline_window_seconds": 900, "unlisted_nodes_retired": true}, 409)
	var b struct {
		Error struct {
			Code    string
			Details []map[string]string
		}
	}
	if err := json.Unmarshal(r.body, &b); err != nil || b.Error.Code != "ADHESION_REFUSED" {
		t.Fatalf("%s", r.body)
	}
	found := false
	for _, d := range b.Error.Details {
		found = found || d["code"] == service.BlockCompetingAuth
	}
	if !found {
		t.Fatalf("blockers %v", b.Error.Details)
	}
	if x.call("GET", "/apis/"+api+"/adhesion", admin, env, nil, 200).data(t)["state"] != repository.AdhesionNone {
		t.Fatal("a refused adhesion left the API adhered")
	}
}

// A plan tells where it is deployed, and at which revision: the console
// shows the revision an environment serves and what closing it ends.
func TestAPlanListsTheEnvironmentsThatServeIt(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	env := x.env.String()
	api, plan, _ := published(t, x, admin, "deployed-plans")
	deployments := func(p map[string]any) []any {
		t.Helper()
		d, ok := p["deployments"].([]any)
		if !ok {
			t.Fatalf("no deployments: %v", p)
		}
		return d
	}
	before := x.call("GET", "/apis/"+api+"/plans/"+plan, admin, "", nil, 200).data(t)
	if d := deployments(before); len(d) != 0 {
		t.Fatalf("before the adhesion: %v", d)
	}
	x.call("POST", "/apis/"+api+"/adhesion", admin, env, map[string]any{"offline_window_seconds": 900, "unlisted_nodes_retired": true}, 200)
	want := []any{map[string]any{"environment_id": env, "revision": float64(1)}}
	got := x.call("GET", "/apis/"+api+"/plans/"+plan, admin, "", nil, 200).data(t)
	if d := deployments(got); !reflect.DeepEqual(d, want) {
		t.Fatalf("get: %v", d)
	}
	var list struct {
		Data []map[string]any `json:"data"`
	}
	r := x.call("GET", "/apis/"+api+"/plans", admin, "", nil, 200)
	if err := json.Unmarshal(r.body, &list); err != nil || len(list.Data) != 1 || !reflect.DeepEqual(deployments(list.Data[0]), want) {
		t.Fatalf("list: %s", r.body)
	}
}

// A plan's ETag moves only when what it is read as moves: a redeployment
// that serves the same revisions keeps it, and a close on it passes.
func TestARedeploymentServingTheSameRevisionsKeepsThePlanETag(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	env := x.env.String()
	api, plan, _ := published(t, x, admin, "stable-etag")
	path := "/apis/" + api + "/plans/" + plan
	x.call("POST", "/apis/"+api+"/adhesion", admin, env, map[string]any{"offline_window_seconds": 900, "unlisted_nodes_retired": true}, 200)
	before := x.call("GET", path, admin, "", nil, 200).header.Get("ETag")
	x.call("POST", "/apis/"+api+"/deploy", admin, env, nil, 200)
	after := x.call("GET", path, admin, "", nil, 200).header.Get("ETag")
	if before != after {
		t.Fatalf("ETag %s -> %s after a redeployment serving the same revisions", before, after)
	}
	x.callWith("POST", path+"/close", admin, "", match(after), nil, 200)
}

// Deleting an environment moves only the plans it served: those of other
// APIs keep their ETag.
func TestDeletingAnEnvironmentKeepsTheETagOfPlansItDidNotServe(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	adhesion := map[string]any{"offline_window_seconds": 900, "unlisted_nodes_retired": true}
	second := testdb.Env(t, x.pool, "leaving")
	served, servedPlan, _ := published(t, x, admin, "served-there")
	other, otherPlan, _ := published(t, x, admin, "not-there")
	for _, env := range []string{x.env.String(), second.String()} {
		x.call("POST", "/apis/"+served+"/adhesion", admin, env, adhesion, 200)
	}
	// Same routes as the first API: in an environment of its own.
	x.call("POST", "/apis/"+other+"/adhesion", admin, testdb.Env(t, x.pool, "staying").String(), adhesion, 200)
	etag := func(api, plan string) string {
		return x.call("GET", "/apis/"+api+"/plans/"+plan, admin, "", nil, 200).header.Get("ETag")
	}
	moved, kept := etag(served, servedPlan), etag(other, otherPlan)
	if err := repository.NewEnvironmentRepository(x.pool).Delete(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	if etag(served, servedPlan) == moved {
		t.Error("the plan served in the deleted environment kept its ETag")
	}
	if got := etag(other, otherPlan); got != kept {
		t.Errorf("a plan the environment did not serve moved: %s -> %s", kept, got)
	}
}
