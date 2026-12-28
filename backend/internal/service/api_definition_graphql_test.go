// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

type graphqlFixture struct {
	ctx   context.Context
	env   uuid.UUID
	store *repository.GatewayConfigRepository
	defs  *repository.ApiDefinitionRepository
	deps  *repository.ApiDeploymentRepository
	svc   *ApiDefinitionService
}

func newGraphQLFixture(t *testing.T) graphqlFixture {
	t.Helper()
	pool, _ := testdb.Pool(t)
	f := graphqlFixture{ctx: context.Background(), env: testdb.Env(t, pool, "gql")}
	reg := NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), zap.NewNop())
	f.store = repository.NewGatewayConfigRepository(pool)
	reg.SetStore(f.store)
	f.defs = repository.NewApiDefinitionRepository(pool)
	f.deps = repository.NewApiDeploymentRepository(pool)
	f.svc = NewApiDefinitionService(f.defs, f.deps, reg, nil, zap.NewNop())
	return f
}

func (f graphqlFixture) api(t *testing.T, graphql string) *model.ApiDefinition {
	t.Helper()
	entry := `{"uri":"/graphql","methods":["POST"]`
	if graphql != "" {
		entry += `,"graphql":` + graphql
	}
	entry += `}`
	api := &model.ApiDefinition{Name: "example", SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"example","endpoint":{"nodes":{"example:80":1}},` +
			`"flows":[{"id":"f1","name":"query","entrypoint":` + entry + `,"policies":[]}]}`)}
	if err := f.defs.Create(f.ctx, api); err != nil {
		t.Fatal(err)
	}
	return api
}

func (f graphqlFixture) count(t *testing.T, kind string) int {
	t.Helper()
	got, err := f.store.List(f.ctx, f.env, kind)
	if err != nil {
		t.Fatal(err)
	}
	return len(got)
}

func (f graphqlFixture) routes(t *testing.T) []map[string]any {
	t.Helper()
	raw, err := f.store.List(f.ctx, f.env, "routes")
	if err != nil {
		t.Fatal(err)
	}
	out := make([]map[string]any, len(raw))
	for i, r := range raw {
		if err := json.Unmarshal(r, &out[i]); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A flow's GraphQL filter becomes conditions of its route, on the
// variables the gateway reads from the request's operation; the root
// fields are those the route lets an operation select.
func TestDeployTranslatesGraphQLMatchingToRouteVars(t *testing.T) {
	for name, tc := range map[string]struct{ graphql, vars string }{
		"operation":   {`{"operation":"query"}`, `[["graphql_operation","==","query"]]`},
		"name":        {`{"name":"GetUser"}`, `[["graphql_name","==","GetUser"]]`},
		"root fields": {`{"root_fields":["user"," posts ",""]}`, `[["graphql_root_fields","in",["user","posts"]]]`},
		"all": {`{"operation":"mutation","name":"AddUser","root_fields":["addUser"]}`,
			`[["graphql_operation","==","mutation"],["graphql_name","==","AddUser"],["graphql_root_fields","in",["addUser"]]]`},
	} {
		t.Run(name, func(t *testing.T) {
			f := newGraphQLFixture(t)
			api := f.api(t, tc.graphql)
			if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil); err != nil {
				t.Fatalf("deploy: %v", err)
			}
			routes := f.routes(t)
			if len(routes) != 1 {
				t.Fatalf("%d routes", len(routes))
			}
			if got := jsonOf(t, routes[0]["vars"]); got != tc.vars {
				t.Fatalf("vars %s, want %s", got, tc.vars)
			}
			// ahead of a flow on the same path without a filter
			if routes[0]["priority"] != float64(1) {
				t.Fatalf("priority %v", routes[0]["priority"])
			}
		})
	}
}

// With version headers, the filter adds to the version condition, and each
// strategy keeps filtered flows ahead of the others on its level: explicit
// versions first, the default version last.
func TestGraphQLMatchingKeepsTheVersionStrategiesInOrder(t *testing.T) {
	f := newGraphQLFixture(t)
	api := &model.ApiDefinition{Name: "example", SyncStatus: "draft", Version: "v2", LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"example","routing_mode":"header","is_default_version":true,` +
			`"endpoint":{"nodes":{"example:80":1}},"flows":[` +
			`{"id":"f1","name":"users","entrypoint":{"uri":"/graphql","graphql":{"root_fields":["users"]}},"policies":[]},` +
			`{"id":"f2","name":"rest","entrypoint":{"uri":"/graphql"},"policies":[]}]}`)}
	if err := f.defs.Create(f.ctx, api); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	got := map[string]string{}
	for _, r := range f.routes(t) {
		labels, _ := r["labels"].(map[string]any)
		key := r["name"].(string)
		priority, _ := r["priority"].(float64)
		got[key] = fmt.Sprintf("%v %s %v", labels["_fuseone_strategy"], jsonOf(t, r["vars"]), priority)
	}
	want := map[string]string{
		"example - users (header)":  `header [["http_x_api_version","==","v2"],["graphql_root_fields","in",["users"]]] 1`,
		"example - users (default)": `default [["graphql_root_fields","in",["users"]]] -1`,
		"example - rest (header)":   `header [["http_x_api_version","==","v2"]] 0`,
		"example - rest (default)":  `default null -2`,
	}
	if jsonOf(t, got) != jsonOf(t, want) {
		t.Fatalf("routes\n%s\nwant\n%s", jsonOf(t, got), jsonOf(t, want))
	}
}

// What the gateway cannot match, or a filter it cannot read, is refused
// before anything is written: the route would otherwise take every
// operation on its path.
func TestDeployRefusesGraphQLMatchingTheGatewayCannotApply(t *testing.T) {
	for name, tc := range map[string]struct{ graphql, says string }{
		"subscription": {`{"operation":"subscription"}`, "subscription"},
		"operation":    {`{"operation":"Query"}`, "operation"},
		"name":         {`{"name":"Get User"}`, "name"},
		"root field":   {`{"root_fields":["user","1st"]}`, "1st"},
		"unreadable":   {`{"root_fields":"user"}`, "unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newGraphQLFixture(t)
			api := f.api(t, tc.graphql)
			_, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil)
			if !errors.Is(err, ErrGraphQLMatchInvalid) {
				t.Fatalf("deploy: %v", err)
			}
			if !strings.Contains(err.Error(), `"query"`) || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("error does not name the flow and the problem: %v", err)
			}
			if n, s := f.count(t, "routes"), f.count(t, "services"); n != 0 || s != 0 {
				t.Fatalf("written: %d routes, %d services", n, s)
			}
			if d, _ := f.deps.GetByAPIAndEnv(f.ctx, api.ID, f.env); d != nil {
				t.Fatal("deployment recorded")
			}
			if got, _ := f.defs.GetByID(f.ctx, api.ID); got.SyncStatus != "draft" {
				t.Fatalf("sync status %q", got.SyncStatus)
			}
		})
	}
}

// An API already deployed keeps its routes when a filter added later is
// refused, and gets the filter when it is valid.
func TestRedeployWithGraphQLMatching(t *testing.T) {
	f := newGraphQLFixture(t)
	api := f.api(t, "")
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil); err != nil {
		t.Fatal(err)
	}
	before, err := f.store.List(f.ctx, f.env, "routes")
	if err != nil || len(before) != 1 {
		t.Fatalf("routes %v %v", before, err)
	}
	edit := func(graphql string) {
		cur, _ := f.defs.GetByID(f.ctx, api.ID)
		var def map[string]any
		if err := json.Unmarshal(cur.Definition, &def); err != nil {
			t.Fatal(err)
		}
		entry := def["flows"].([]any)[0].(map[string]any)["entrypoint"].(map[string]any)
		entry["graphql"] = json.RawMessage(graphql)
		if err := f.defs.Update(f.ctx, api.ID, cur.Name, cur.Description, json.RawMessage(jsonOf(t, def)), "modified"); err != nil {
			t.Fatal(err)
		}
	}
	edit(`{"operation":"subscription"}`)
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil); !errors.Is(err, ErrGraphQLMatchInvalid) {
		t.Fatalf("deploy: %v", err)
	}
	after, _ := f.store.List(f.ctx, f.env, "routes")
	if len(after) != 1 || string(after[0]) != string(before[0]) {
		t.Fatalf("routes changed: %s -> %s", before, after)
	}
	edit(`{"operation":"mutation"}`)
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	routes := f.routes(t)
	if len(routes) != 1 || jsonOf(t, routes[0]["vars"]) != `[["graphql_operation","==","mutation"]]` {
		t.Fatalf("routes %v", routes)
	}
}

// An empty filter, as the editor leaves it once cleared, deploys.
func TestDeployAcceptsAnEmptyGraphQLMatch(t *testing.T) {
	for name, graphql := range map[string]string{
		"empty object": `{}`,
		"empty fields": `{"operation":"","name":"","root_fields":[]}`,
		"null":         `null`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newGraphQLFixture(t)
			api := f.api(t, graphql)
			if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil); err != nil {
				t.Fatalf("deploy: %v", err)
			}
			routes := f.routes(t)
			if len(routes) != 1 || routes[0]["vars"] != nil || routes[0]["priority"] != nil {
				t.Fatalf("routes %v", routes)
			}
		})
	}
}

// API clients may use JSON directly. A bad filter must never turn into a
// successful deployment with a missing or incomplete condition.
func TestReview153RefusesInvalidGraphQLFields(t *testing.T) {
	for name, filter := range map[string]string{
		"misspelled only field": `{"rootFields":["users"]}`,
		"partly recognized":     `{"operation":"query","rootFields":["users"]}`,
		"null list item":        `{"root_fields":[null]}`,
		"operation overwritten": `{"Operation":"subscription","operation":""}`,
		"name overwritten":      `{"NAME":"FindUser","name":""}`,
		"roots overwritten":     `{"ROOT_FIELDS":["users"],"root_fields":[]}`,
		"null overwritten":      `{"ROOT_FIELDS":[null],"root_fields":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newGraphQLFixture(t)
			api := f.api(t, filter)
			_, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil)
			if !errors.Is(err, ErrGraphQLMatchInvalid) || f.count(t, "routes") != 0 || f.count(t, "services") != 0 {
				t.Fatalf("deploy error=%v, services=%d, routes=%s", err, f.count(t, "services"), jsonOf(t, f.routes(t)))
			}
		})
	}
}

func TestReview153FilterKeyMatchesPublishedKey(t *testing.T) {
	f := newGraphQLFixture(t)
	api := f.api(t, `{"operation":"query"}`)
	edited := strings.Replace(string(api.Definition), `"graphql":`, `"GraphQL":`, 1)
	_, err := f.svc.DeploySnapshot(f.ctx, api.ID, f.env, nil, json.RawMessage(edited))
	if !errors.Is(err, ErrGraphQLMatchInvalid) || f.count(t, "routes") != 0 || f.count(t, "services") != 0 {
		t.Fatalf("deploy error=%v, services=%d, routes=%s", err, f.count(t, "services"), jsonOf(t, f.routes(t)))
	}
}
