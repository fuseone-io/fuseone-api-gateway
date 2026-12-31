// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/fuseone/api-gateway/internal/testdb"
)

func TestSlugCannotMoveThroughAnUpdateByID(t *testing.T) {
	x := newExchange(t)
	_, s := x.user("pipeline", "apis:read", "apis:write")
	const path = "/apis/by-slug/orders"
	d := x.call("PUT", path, s, "", upsertBody("Orders", "", ordersDefinition), 201).data(t)
	for _, slug := range []string{`"different"`, `null`, `""`} {
		x.call("PUT", "/apis/"+d["id"].(string), s, "", `{"slug":`+slug+`,"name":"changed","definition":{}}`, 400)
	}
	got := x.call("GET", path, s, "", nil, 200).data(t)
	if got["name"] != d["name"] || got["updated_at"] != d["updated_at"] || countSlug(t, x, "different") != 0 {
		t.Fatal("a refused update by ID changed the definition")
	}
}

func TestSlugRequiresStableFlowIDs(t *testing.T) {
	x := newExchange(t)
	_, s := x.user("pipeline", "apis:write", "apis:read")
	for i, flows := range []string{`[{}]`, `[{"id":""}]`, `[{"id":"a"},{"id":"a"}]`, `[{"id":1}]`} {
		slug := fmt.Sprintf("ambiguous-%d", i)
		body := upsertBody("orders", "", `{"flows":`+flows+`}`)
		x.call("PUT", "/apis/by-slug/"+slug, s, "", body, 400)
		if countSlug(t, x, slug) != 0 {
			t.Errorf("created a slug with flows %s", flows)
		}
	}
	// Preserve the existing contract of POST and PUT by ID.
	legacy := upsertBody("legacy", "", `{"flows":[{}]}`)
	id := x.call("POST", "/apis", s, "", legacy, 201).data(t)["id"].(string)
	x.call("PUT", "/apis/"+id, s, "", legacy, 200)
}

func TestSlugDeployKeepsExactNumbers(t *testing.T) {
	x := newExchange(t)
	_, s := x.user("pipeline", "apis:write", "apis:read", "routes:read")
	const path = "/apis/by-slug/orders"
	const large = "9007199254740993"
	def := strings.Replace(ordersDefinition, `"id":"list"`, `"id":"list","policies":[{"name":"limit-count","enabled":true,"config":{"time_window":60,"count":`+large+`}}]`, 1)
	body := upsertBody("Orders", "", def)
	id := x.call("PUT", path, s, "", body, 201).data(t)["id"].(string)
	d := x.call("POST", "/apis/"+id+"/deploy", s, x.env.String(), nil, 200)
	if d.status != 200 {
		t.Fatalf("deployment failed with status %d", d.status)
	}
	if !bytes.Contains(d.body, []byte(large)) {
		t.Error("deployment rounded the definition")
	}
	rid := d.data(t)["route_ids"].([]any)[0].(string)
	route := x.call("GET", "/gateway/routes/"+rid, s, x.env.String(), nil, 200)
	if !bytes.Contains(route.body, []byte(large)) {
		t.Error("deployment rounded the policy")
	}
	again := x.call("PUT", path, s, "", body, 200).data(t)
	if again["sync_status"] != "synced" || again["updated_at"] != d.data(t)["updated_at"] {
		t.Error("an identical apply put the API out of sync after deployment")
	}
}

func TestSlugRedeployReusesEachEnvironmentsOwnRoutes(t *testing.T) {
	x := newExchange(t)
	_, s := x.user("pipeline", "apis:write", "apis:read", "routes:write", "routes:read")
	a, b := x.env.String(), testdb.Env(t, x.pool, "target").String()
	const path = "/apis/by-slug/orders"
	body := upsertBody("Orders", "", ordersDefinition)
	id := x.call("PUT", path, s, "", body, 201).data(t)["id"].(string)
	deploy := func(env string) []any {
		t.Helper()
		return x.call("POST", "/apis/"+id+"/deploy", s, env, nil, 200).data(t)["route_ids"].([]any)
	}
	left := deploy(a)
	// The same route ID in another environment can belong to someone else.
	foreign := "/gateway/routes/" + left[0].(string)
	x.call("PUT", foreign, s, b, `{"uri":"/other","upstream":{"nodes":{"other:80":1}}}`, 200)
	right := deploy(b)
	if left[0] == right[0] {
		t.Fatal("the target already owned this ID")
	}
	ra, rb := x.revision(a), x.revision(b)
	for _, step := range []struct {
		env    string
		routes []any
	}{{a, left}, {b, right}} {
		x.call("PUT", path, s, "", body, 200)
		if got := deploy(step.env); fmt.Sprint(got) != fmt.Sprint(step.routes) {
			t.Errorf("redeploy replaced %v with %v", step.routes, got)
		}
	}
	if x.revision(a) != ra || x.revision(b) != rb {
		t.Errorf("repeated deployments moved revisions %d/%d to %d/%d", ra, rb, x.revision(a), x.revision(b))
	}
	if x.call("GET", foreign, s, b, nil, 200).data(t)["value"].(map[string]any)["uri"] != "/other" {
		t.Error("replaced an unrelated route")
	}
}

func TestGatewayRepeatComparesTheNumbersTheClientSent(t *testing.T) {
	x := newExchange(t)
	_, s := x.user("pipeline", "routes:write", "routes:read")
	env := x.env.String()
	const path = "/gateway/routes/precision"
	const body = `{"uri":"/one","plugins":{"limit-count":{"n":9007199254740992,"weight":1,"small":1e-4}}}`
	x.call("PUT", path, s, env, body, 200)
	rev := x.revision(env)
	// Ensure a false difference is visible even within the same second.
	if _, err := x.pool.Exec(context.Background(), `UPDATE gateway_resources SET value=jsonb_set(value,'{update_time}','1') WHERE environment_id=$1 AND resource_id='precision'`, env); err != nil {
		t.Fatal(err)
	}
	x.call("PUT", path, s, env, body, 200)
	if x.revision(env) != rev {
		t.Error("replaying the exponent changed the revision")
	}
	const large = "9007199254740993"
	changed := strings.Replace(body, "9007199254740992", large, 1)
	before := x.revision(env)
	x.call("PUT", path, s, env, changed, 200)
	if x.revision(env) != before+1 {
		t.Error("changing a large integer was ignored")
	}
	x.call("PATCH", path, s, env, `{"uri":"/two"}`, 200)
	var n string
	if err := x.pool.QueryRow(context.Background(), `SELECT value #>> '{plugins,limit-count,n}' FROM gateway_resources WHERE environment_id=$1 AND resource_id='precision'`, env).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != large {
		t.Errorf("stored %s, want %s", n, large)
	}
	before = x.revision(env)
	x.call("PATCH", path, s, env, `{"plugins":{"limit-count":{"weight":1.0}}}`, 200)
	if x.revision(env) != before+1 {
		t.Error("1 and 1.0 lost their distinct representations")
	}
	if got := x.call("GET", path, s, env, nil, 200); !bytes.Contains(got.body, []byte(large)) || !bytes.Contains(got.body, []byte(`"weight":1.0`)) {
		t.Error("GET did not return the exact numbers")
	}
	before = x.revision(env)
	x.call("PATCH", path, s, env, `{"plugins":{"limit-count":{"weight":1.0}}}`, 200)
	if x.revision(env) != before {
		t.Error("repeating the decimal changed the revision")
	}
	x.call("PUT", path, s, env, body+`{}`, 400)
}
