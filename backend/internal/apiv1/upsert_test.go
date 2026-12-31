// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/testdb"
)

// revision is the environment's gateway configuration revision.
func (x *exchange) revision(env string) int64 {
	x.t.Helper()
	var rev int64
	err := x.pool.QueryRow(context.Background(),
		`SELECT COALESCE((SELECT revision FROM gateway_config_revisions WHERE environment_id = $1), 0)`, env).Scan(&rev)
	if err != nil {
		x.t.Fatal(err)
	}
	return rev
}

// A declarative client applies the same resources again and again: a
// write that changes nothing leaves the environment's revision, and what
// is stored, as they are. Each environment keeps its own.
func TestRepeatedGatewayWritesKeepTheRevision(t *testing.T) {
	x := newExchange(t)
	_, session := x.user("automation", "routes:read", "routes:write", "ssl:read", "ssl:write")
	env, other := x.env.String(), testdb.Env(t, x.pool, "secondary").String()
	const path = "/gateway/routes/orders"
	body := `{"uri":"/orders","upstream":{"type":"roundrobin","nodes":{"127.0.0.1:8080":1}}}`

	first := x.call("PUT", path, session, env, body, 200).data(t)
	rev := x.revision(env)
	time.Sleep(1100 * time.Millisecond) // update_time is in seconds
	again := x.call("PUT", path, session, env, body, 200).data(t)
	x.call("PATCH", path, session, env, `{"uri":"/orders"}`, 200)
	if got := x.revision(env); got != rev {
		t.Errorf("repeating the route moved the revision from %d to %d", rev, got)
	}
	if fmt.Sprint(again["value"]) != fmt.Sprint(first["value"]) {
		t.Errorf("repeating the route changed it:\n%v\n%v", first["value"], again["value"])
	}

	// The same ID in another environment is another resource.
	otherRev := x.revision(other)
	x.call("PUT", path, session, other, `{"uri":"/elsewhere","upstream":{"type":"roundrobin","nodes":{"127.0.0.1:8080":1}}}`, 200)
	if x.revision(other) != otherRev+1 || x.revision(env) != rev {
		t.Errorf("a write moved the wrong environment: %d→%d, %d→%d", otherRev, x.revision(other), rev, x.revision(env))
	}
	if v := x.call("GET", path, session, env, nil, 200).data(t)["value"].(map[string]any); v["uri"] != "/orders" {
		t.Errorf("another environment's write changed this one: %v", v["uri"])
	}

	// A change moves the revision once.
	x.call("PUT", path, session, env, strings.Replace(body, "/orders", "/orders/v2", 1), 200)
	if got := x.revision(env); got != rev+1 {
		t.Errorf("a change moved the revision from %d to %d, want %d", rev, got, rev+1)
	}

	// A certificate sent again, key included, changes nothing either.
	cert, key := certificate(t, "repeat.example")
	ssl, _ := json.Marshal(map[string]any{"cert": cert, "key": key, "snis": []string{"repeat.example"}})
	x.call("PUT", "/gateway/ssls/repeat", session, env, string(ssl), 200)
	rev = x.revision(env)
	time.Sleep(1100 * time.Millisecond)
	x.call("PUT", "/gateway/ssls/repeat", session, env, string(ssl), 200)
	if got := x.revision(env); got != rev {
		t.Errorf("repeating the certificate moved the revision from %d to %d", rev, got)
	}
}

const ordersDefinition = `{"name":"orders","endpoint":{"nodes":{"example:80":1}},` +
	`"flows":[{"id":"list","name":"list","entrypoint":{"uri":"/orders","methods":["GET"]}},` +
	`{"id":"create","name":"create","entrypoint":{"uri":"/orders","methods":["POST"]}}]}`

func upsertBody(name, description, definition string) string {
	return fmt.Sprintf(`{"name":%q,"description":%q,"definition":%s}`, name, description, definition)
}

// PUT /apis/by-slug/{slug} creates the API definition the client names, or
// replaces it; sent again unchanged, it changes nothing.
func TestApiDefinitionsConvergeBySlug(t *testing.T) {
	x := newExchange(t)
	_, session := x.user("automation", "apis:read", "apis:write")
	const path = "/apis/by-slug/orders"
	body := upsertBody("Orders", "the orders API", ordersDefinition)

	x.call("GET", path, session, "", nil, 404)
	created := x.call("PUT", path, session, "", body, 201).data(t)
	id, _ := created["id"].(string)
	if id == "" || created["slug"] != "orders" || created["name"] != "Orders" || created["sync_status"] != "draft" {
		t.Fatalf("created %v", created)
	}
	read := x.call("GET", path, session, "", nil, 200).data(t)
	if read["id"] != id || read["slug"] != "orders" {
		t.Errorf("read by slug %v", read)
	}

	time.Sleep(10 * time.Millisecond)
	again := x.call("PUT", path, session, "", body, 200).data(t)
	if again["id"] != id || again["updated_at"] != created["updated_at"] || again["sync_status"] != "draft" {
		t.Errorf("the same PUT changed the definition:\n%v\n%v", created, again)
	}
	// Key order and spacing do not make a change.
	reordered := `{"definition":` + strings.ReplaceAll(ordersDefinition, ",", ", ") + `,"description":"the orders API","name":"Orders"}`
	if same := x.call("PUT", path, session, "", reordered, 200).data(t); same["updated_at"] != created["updated_at"] {
		t.Error("the same definition, written differently, was stored again")
	}

	changed := x.call("PUT", path, session, "", upsertBody("Orders", "renamed", ordersDefinition), 200).data(t)
	if changed["id"] != id || changed["description"] != "renamed" || changed["updated_at"] == created["updated_at"] {
		t.Errorf("a change was not stored: %v", changed)
	}

	// The slug is the definition's own: an update by ID keeps it, and no
	// body sets it.
	byID := x.call("PUT", "/apis/"+id, session, "", upsertBody("Orders", "by id", ordersDefinition), 200).data(t)
	if byID["slug"] != "orders" {
		t.Errorf("an update by ID dropped the slug: %v", byID["slug"])
	}
	x.call("PUT", path, session, "", `{"slug":"other","name":"Orders","definition":{}}`, 400)
	x.call("POST", "/apis", session, "", `{"slug":"orders","name":"Orders","definition":{}}`, 400)
	if n := countSlug(t, x, "orders"); n != 1 {
		t.Errorf("%d definitions hold the slug", n)
	}

	// A definition without a slug is not reached by one.
	plain := x.call("POST", "/apis", session, "", upsertBody("plain", "", `{"flows":[]}`), 201).data(t)
	if _, has := plain["slug"]; has {
		t.Errorf("a definition created by POST has a slug: %v", plain["slug"])
	}

	// What the body must be is what PUT /apis/{id} takes.
	for _, bad := range []string{`{"definition":{}}`, `{"name":"","definition":{}}`, `{"name":"x","definition":[]}`,
		`{"name":"x","definition":null}`, `{"name":"x"}`, `{"Name":"x","definition":{}}`} {
		x.call("PUT", path, session, "", bad, 400)
	}
	if read := x.call("GET", path, session, "", nil, 200).data(t); read["description"] != "by id" {
		t.Errorf("a refused body changed the definition: %v", read["description"])
	}
}

func countSlug(t *testing.T, x *exchange, slug string) int {
	t.Helper()
	var n int
	if err := x.pool.QueryRow(context.Background(), `SELECT count(*) FROM api_definitions WHERE slug = $1`, slug).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A slug is lower-case letters, digits and inner hyphens, at most 100.
func TestApiSlugsAreChecked(t *testing.T) {
	x := newExchange(t)
	_, session := x.user("automation", "apis:read", "apis:write")
	body := upsertBody("x", "", `{"flows":[]}`)
	for _, slug := range []string{"Orders", "-orders", "orders-", "or ders", "or_ders", "or.ders", "órders",
		strings.Repeat("a", 101), "orders\x00", "orders\n"} {
		x.call("PUT", "/apis/by-slug/"+url.PathEscape(slug), session, "", body, 400)
		x.call("GET", "/apis/by-slug/"+url.PathEscape(slug), session, "", nil, 400)
	}
	for _, slug := range []string{"a", "0", "orders-v2", strings.Repeat("a", 100)} {
		x.call("PUT", "/apis/by-slug/"+url.PathEscape(slug), session, "", body, 201)
	}
}

// After a deployment, the client sends its definition as it wrote it,
// without the IDs the gateway gave its service and routes: the definition
// is the same, the API stays in sync, and deploying it again changes
// nothing in that environment or in another.
func TestADeployedSlugConverges(t *testing.T) {
	x := newExchange(t)
	_, session := x.user("automation", "apis:read", "apis:write")
	env, other := x.env.String(), testdb.Env(t, x.pool, "secondary").String()
	const path = "/apis/by-slug/orders"
	body := upsertBody("Orders", "", ordersDefinition)

	id := x.call("PUT", path, session, "", body, 201).data(t)["id"].(string)
	deployed := x.call("POST", "/apis/"+id+"/deploy", session, env, nil, 200).data(t)
	routes := fmt.Sprint(deployed["route_ids"])
	if deployed["sync_status"] != "synced" || !strings.Contains(fmt.Sprint(deployed["definition"]), "routeIds") {
		t.Fatalf("deployed %v", deployed)
	}
	rev, otherRev := x.revision(env), x.revision(other)

	time.Sleep(1100 * time.Millisecond)
	again := x.call("PUT", path, session, "", body, 200).data(t)
	if again["sync_status"] != "synced" || again["updated_at"] != deployed["updated_at"] {
		t.Errorf("the definition as written moved a deployed API out of sync: %v", again["sync_status"])
	}
	redeployed := x.call("POST", "/apis/"+id+"/deploy", session, env, nil, 200).data(t)
	if got := x.revision(env); got != rev {
		t.Errorf("deploying an unchanged API moved the revision from %d to %d", rev, got)
	}
	if fmt.Sprint(redeployed["route_ids"]) != routes {
		t.Errorf("deploying again replaced the routes: %s, then %v", routes, redeployed["route_ids"])
	}
	if got := x.revision(other); got != otherRev {
		t.Errorf("deploying to one environment moved another from %d to %d", otherRev, got)
	}

	// The other environment gets its own deployment, and deploying there
	// again changes nothing either.
	x.call("POST", "/apis/"+id+"/deploy", session, other, nil, 200)
	otherRev = x.revision(other)
	x.call("POST", "/apis/"+id+"/deploy", session, other, nil, 200)
	if got := x.revision(other); got != otherRev || x.revision(env) != rev {
		t.Errorf("revisions moved: %d→%d, %d→%d", otherRev, got, rev, x.revision(env))
	}

	// A real change is a change: out of sync, then deployed on the same routes.
	moved := strings.Replace(ordersDefinition, `"uri":"/orders","methods":["GET"]`, `"uri":"/orders/list","methods":["GET"]`, 1)
	if changed := x.call("PUT", path, session, "", upsertBody("Orders", "", moved), 200).data(t); changed["sync_status"] != "out_of_sync" {
		t.Errorf("a change left the API %v", changed["sync_status"])
	}
	redeployed = x.call("POST", "/apis/"+id+"/deploy", session, env, nil, 200).data(t)
	if got := x.revision(env); got <= rev {
		t.Errorf("deploying a change did not move the revision (%d)", got)
	}
	if fmt.Sprint(redeployed["route_ids"]) != routes {
		t.Errorf("a changed flow got new routes: %s, then %v", routes, redeployed["route_ids"])
	}
}

// An update by ID that changes nothing leaves a deployed API in sync.
func TestAnUnchangedUpdateKeepsTheApiInSync(t *testing.T) {
	x := newExchange(t)
	_, session := x.user("author", "apis:read", "apis:write")
	id := x.call("POST", "/apis", session, "", upsertBody("orders", "", ordersDefinition), 201).data(t)["id"].(string)
	deployed := x.call("POST", "/apis/"+id+"/deploy", session, x.env.String(), nil, 200).data(t)
	stored, _ := json.Marshal(deployed["definition"])
	same := x.call("PUT", "/apis/"+id, session, "", upsertBody("orders", "", string(stored)), 200).data(t)
	if same["sync_status"] != "synced" || same["updated_at"] != deployed["updated_at"] {
		t.Errorf("an unchanged update: %v at %v, was synced at %v", same["sync_status"], same["updated_at"], deployed["updated_at"])
	}
	if changed := x.call("PUT", "/apis/"+id, session, "", upsertBody("orders", "changed", string(stored)), 200).data(t); changed["sync_status"] != "out_of_sync" {
		t.Errorf("a change left the API %v", changed["sync_status"])
	}
}

// Clients racing on one slug make one definition: one of them creates it,
// and the others find it.
func TestConcurrentUpsertsMakeOneDefinition(t *testing.T) {
	x := newExchange(t)
	_, session := x.user("automation", "apis:read", "apis:write")
	for round, bodies := range [][]string{
		{upsertBody("Orders", "", ordersDefinition)},
		{upsertBody("Orders", "a", ordersDefinition), upsertBody("Orders", "b", ordersDefinition)},
	} {
		slug := fmt.Sprintf("race-%d", round)
		const clients = 8
		codes := make([]int, clients)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range clients {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				codes[i] = send(x, "PUT", "/apis/by-slug/"+slug, session, bodies[i%len(bodies)]).Code
			}()
		}
		close(start)
		wg.Wait()
		created := 0
		for _, c := range codes {
			switch c {
			case 201:
				created++
			case 200:
			default:
				t.Errorf("%s: a racing PUT answered %d", slug, c)
			}
		}
		if created != 1 || countSlug(t, x, slug) != 1 {
			t.Errorf("%s: %d created, %d stored, want one", slug, created, countSlug(t, x, slug))
		}
	}
}

// Every call is authorized as it is made: a repeat is no exception, and a
// service account's token converges as a person's session does.
func TestEachUpsertIsAuthorized(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	_, reader := x.user("reader", "apis:read")
	body := upsertBody("Orders", "", ordersDefinition)
	x.call("PUT", "/apis/by-slug/orders", "", "", body, 401)
	x.call("PUT", "/apis/by-slug/orders", reader, "", body, 403)
	x.call("PUT", "/apis/by-slug/orders", admin, "", body, 201)
	x.call("GET", "/apis/by-slug/orders", reader, "", nil, 200)
	x.call("PUT", "/apis/by-slug/orders", reader, "", body, 403)
	_, other := x.user("routes", "routes:read", "routes:write")
	x.call("GET", "/apis/by-slug/orders", other, "", nil, 403)

	var role uuid.UUID
	if err := x.pool.QueryRow(context.Background(),
		`INSERT INTO roles (name, permissions) VALUES ($1, '["apis:read","apis:write"]') RETURNING id`,
		"upsert-"+uuid.NewString()[:8]).Scan(&role); err != nil {
		t.Fatal(err)
	}
	sa := x.call("POST", "/service-accounts", admin, "", map[string]any{
		"username": "terraform-" + uuid.NewString()[:8], "display_name": "Terraform", "role_id": role}, 201).data(t)
	expires := time.Now().Add(7 * 24 * time.Hour).UTC().Format(time.RFC3339)
	tok := x.call("POST", "/service-accounts/"+sa["id"].(string)+"/tokens", admin, "", map[string]any{
		"name": "ci", "permissions": []string{"apis:read", "apis:write"}, "expires_at": expires}, 201).data(t)
	token, tokenID := tok["token"].(string), tok["id"].(string)
	x.call("PUT", "/apis/by-slug/orders", token, "", body, 200)
	x.call("PUT", "/apis/by-slug/payments", token, "", upsertBody("Payments", "", `{"flows":[]}`), 201)

	// Its role narrows: the next call, a repeat included, is refused.
	if _, err := x.pool.Exec(context.Background(), `UPDATE roles SET permissions = '["apis:read"]' WHERE id = $1`, role); err != nil {
		t.Fatal(err)
	}
	x.call("PUT", "/apis/by-slug/orders", token, "", body, 403)
	x.call("GET", "/apis/by-slug/orders", token, "", nil, 200)
	x.call("DELETE", "/service-accounts/"+sa["id"].(string)+"/tokens/"+tokenID, admin, "", nil, 200)
	x.call("GET", "/apis/by-slug/orders", token, "", nil, 401)
}
