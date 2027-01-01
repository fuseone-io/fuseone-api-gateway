// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// newBindingFixture is an environment where generic writes are checked
// against the APIs that adhered there, as in the gateway API.
func newBindingFixture(t *testing.T) *adhesionFixture {
	t.Helper()
	f := newAdhesionFixture(t, true)
	f.store.SetChangeGuard(f.svc.CheckAdheredAPIs)
	return f
}

func (f *adhesionFixture) adhere(api *model.ApiDefinition) *model.ApiDeployment {
	f.t.Helper()
	if _, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin); err != nil {
		f.t.Fatal(err)
	}
	d, err := f.deps.GetByAPIAndEnv(f.ctx, api.ID, f.env)
	f.must(err)
	return d
}

type storedRoute struct {
	ID          string          `json:"id"`
	ServiceID   string          `json:"service_id"`
	PlanBinding json.RawMessage `json:"plan_binding"`
}

func (f *adhesionFixture) storedRoutes(service string) map[string]json.RawMessage {
	f.t.Helper()
	entries, err := f.store.Entries(f.ctx, f.env, "routes")
	f.must(err)
	out := map[string]json.RawMessage{}
	for _, e := range entries {
		var r storedRoute
		f.must(json.Unmarshal(e.Value, &r))
		if service == "" || r.ServiceID == service {
			out[e.ID] = e.Value
		}
	}
	return out
}

func binding(t *testing.T, route json.RawMessage) map[string]any {
	t.Helper()
	var r struct {
		PlanBinding map[string]any `json:"plan_binding"`
	}
	if err := json.Unmarshal(route, &r); err != nil {
		t.Fatal(err)
	}
	return r.PlanBinding
}

func (f *adhesionFixture) revision(api uuid.UUID) float64 {
	f.t.Helper()
	var rev int64
	f.must(f.pool.QueryRow(f.ctx, `SELECT revision FROM api_deployments WHERE api_definition_id = $1 AND environment_id = $2`,
		api, f.env).Scan(&rev))
	return float64(rev)
}

func withValue(t *testing.T, route json.RawMessage, key string, value any) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(route, &m); err != nil {
		t.Fatal(err)
	}
	if value == nil {
		delete(m, key)
	} else {
		m[key] = value
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRoutesInPlansModeCarryTheBindingOfTheirDeployment(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	d := f.adhere(api)
	routes := f.boundRoutes(api.ID)
	if len(routes) != 1 {
		t.Fatalf("%d routes", len(routes))
	}
	check := func(want float64) {
		t.Helper()
		for id, r := range f.boundRoutes(api.ID) {
			b := binding(t, r)
			if b["api_id"] != api.ID.String() || b["deployment_id"] != d.ID.String() || b["deployment_revision"] != want {
				t.Fatalf("route %s: binding %v, want deployment %s revision %v", id, b, d.ID, want)
			}
		}
	}
	check(f.revision(api.ID))
	before := f.revision(api.ID)
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	if f.revision(api.ID) <= before {
		t.Fatalf("revision %v → %v", before, f.revision(api.ID))
	}
	check(f.revision(api.ID))

	// A legacy API never gets one, whatever its definition says.
	legacy := &model.ApiDefinition{Name: "billing", SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"billing","context_path":"/billing","endpoint":{"nodes":{"b:80":1}},` +
			`"plan_binding":{"api_id":"` + api.ID.String() + `"},` +
			`"flows":[{"id":"f1","name":"all","entrypoint":{"uri":"/all","plan_binding":{"api_id":"` + api.ID.String() + `"}},"policies":[]}]}`)}
	f.must(f.defs.Create(f.ctx, legacy))
	if _, err := f.svc.Deploy(f.ctx, legacy.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	ld, err := f.deps.GetByAPIAndEnv(f.ctx, legacy.ID, f.env)
	f.must(err)
	for id, r := range f.storedRoutes(*ld.ServiceID) {
		if b := binding(t, r); b != nil {
			t.Fatalf("legacy route %s bound: %v", id, b)
		}
	}
}

func TestGenericWritesCannotCreateRemoveForgeOrTransferABinding(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	d := f.adhere(api)
	var id string
	var bound json.RawMessage
	for k, v := range f.boundRoutes(api.ID) {
		id, bound = k, v
	}
	owned := func(err error) bool { return isConstraint(err, "plan_binding_owned") }

	if _, err := f.store.Put(f.ctx, f.env, "routes", id, withValue(t, bound, "plan_binding", nil)); !owned(err) {
		t.Fatalf("remove: %v", err)
	}
	forged := binding(t, bound)
	forged["deployment_revision"] = f.revision(api.ID) + 5
	if _, err := f.store.Put(f.ctx, f.env, "routes", id, withValue(t, bound, "plan_binding", forged)); !owned(err) {
		t.Fatalf("forge: %v", err)
	}
	other := json.RawMessage(`{"id":"copy","uri":"/elsewhere","upstream":{"nodes":{"x:80":1}}}`)
	if _, err := f.store.Put(f.ctx, f.env, "routes", "copy", withValue(t, other, "plan_binding", binding(t, bound))); !owned(err) {
		t.Fatalf("transfer: %v", err)
	}
	if _, err := f.store.Delete(f.ctx, f.env, "routes", id); !owned(err) {
		t.Fatalf("delete: %v", err)
	}
	// An import replacing the routes, or a restore's batch, is refused the same.
	all := map[string]map[string]json.RawMessage{"routes": {id: withValue(t, bound, "plan_binding", nil)}}
	if _, err := f.store.ReplaceAll(f.ctx, f.env, all); !owned(err) {
		t.Fatalf("import: %v", err)
	}
	if _, err := f.store.ReplaceAll(f.ctx, f.env, map[string]map[string]json.RawMessage{"routes": {}}); !owned(err) {
		t.Fatalf("import without the route: %v", err)
	}
	_, err := f.store.Batch(f.ctx, f.env, func(repository.BatchReader) ([]repository.Write, error) {
		return []repository.Write{{Kind: "routes", ID: id, Delete: true}}, nil
	})
	if !owned(err) {
		t.Fatalf("restore batch: %v", err)
	}
	// A writer that does not know the guard (an earlier binary) too.
	if _, err := f.pool.Exec(f.ctx, `UPDATE gateway_resources SET value = value - 'plan_binding'
		WHERE environment_id = $1 AND kind = 'routes' AND resource_id = $2`, f.env, id); !owned(err) {
		t.Fatalf("direct update: %v", err)
	}
	if got := f.boundRoutes(api.ID); !slices.Equal([]string{id}, keysOf(got)) || binding(t, got[id]) == nil {
		t.Fatalf("routes after the refusals: %v", got)
	}
	// Even what leaves the binding as it is: the stored route stands in
	// for the API's own, which only its publication writes.
	if _, err := f.store.Put(f.ctx, f.env, "routes", id, withValue(t, bound, "desc", "edited")); !owned(err) {
		t.Fatalf("description: %v", err)
	}
	if got := f.storedRoutes("")[id]; string(got) != string(bound) && !equalJSON(fields(t, got), fields(t, bound)) {
		t.Fatalf("route after the refusals: %s", got)
	}
	_ = d
}

func keysOf(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestLaterChangesAreCheckedAgainstTheAdheredAPIs(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	d := f.adhere(api)
	var id string
	var bound json.RawMessage
	for k, v := range f.boundRoutes(api.ID) {
		id, bound = k, v
	}
	refused := func(what string, err error, code string) {
		t.Helper()
		var r *AdhesionRefusedError
		if !errors.As(err, &r) || !slices.Equal(codes(r.Blockers), []string{code}) {
			t.Fatalf("%s: %v", what, err)
		}
	}
	_, err := f.store.Put(f.ctx, f.env, "global_rules", "g", json.RawMessage(`{"id":"g","plugins":{"key-auth":{}}}`))
	refused("global rule", err, BlockCompetingAuth)
	_, err = f.store.Put(f.ctx, f.env, "platform_flows", "f", json.RawMessage(`{"id":"f","stage":"pre","plugins":{"proxy-cache":{}}}`))
	refused("platform flow", err, BlockSharedCache)
	svc, ok, err := f.store.Get(f.ctx, f.env, "services", *d.ServiceID)
	f.must(err)
	if !ok {
		t.Fatal("no service")
	}
	_, err = f.store.Put(f.ctx, f.env, "services", *d.ServiceID, withValue(t, svc, "plugins", map[string]any{"mocking": map[string]any{}}))
	refused("service", err, BlockLocalReply)
	// The API's own route is written by its publication alone.
	owned := func(what string, err error) {
		t.Helper()
		if !isConstraint(err, "plan_binding_owned") {
			t.Fatalf("%s: %v", what, err)
		}
	}
	_, err = f.store.Put(f.ctx, f.env, "plugin_configs", "pc", json.RawMessage(`{"id":"pc","plugins":{"jwt-auth":{}}}`))
	f.must(err)
	_, err = f.store.Put(f.ctx, f.env, "routes", id, withValue(t, bound, "plugin_config_id", "pc"))
	owned("plugin config", err)
	moved := withValue(t, withValue(t, bound, "plan_binding", binding(t, bound)), "labels", map[string]string{})
	_, err = f.store.Put(f.ctx, f.env, "routes", id, withValue(t, moved, "plugins", map[string]any{
		"proxy-rewrite": map[string]any{"headers": map[string]any{"set": map[string]string{"X-Consumer-Username": "x"}}}}))
	owned("relabelled route", err)

	// Controls are written, and other environments are not concerned.
	_, err = f.store.Put(f.ctx, f.env, "global_rules", "limits", json.RawMessage(`{"id":"limits","plugins":{"limit-count":{"count":9,"time_window":60}}}`))
	f.must(err)
	elsewhere := newBindingFixture(t)
	_, err = elsewhere.store.Put(elsewhere.ctx, elsewhere.env, "global_rules", "g", json.RawMessage(`{"id":"g","plugins":{"key-auth":{}}}`))
	elsewhere.must(err)
}

func TestTheAPIsOwnRoutesIncludeEveryRouteBoundToIt(t *testing.T) {
	api := uuid.New()
	v := view(map[string]map[string]string{"routes": {"moved": `{"id":"moved","uri":"/x","plan_binding":{"api_id":"` +
		api.String() + `","deployment_id":"` + uuid.New().String() + `","deployment_revision":1},"plugins":{"key-auth":{}}}`}})
	v.API = api
	if got := codes(verifyAdhesion(v, "svc", false)); !slices.Equal(got, []string{BlockCompetingAuth}) {
		t.Fatalf("got %v", got)
	}
}

func TestRemovingAnAdheredAPIsDeploymentTakesItsRoutes(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	d := f.adhere(api)
	if err := f.svc.Delete(f.ctx, api.ID); err != nil {
		t.Fatal(err)
	}
	if got, real := f.boundRoutes(api.ID), f.realRoutes(); len(got) != 0 || len(real) != 0 || len(f.storedRoutes(*d.ServiceID)) != 0 {
		t.Fatalf("routes left: %v, %v", got, real)
	}
}
