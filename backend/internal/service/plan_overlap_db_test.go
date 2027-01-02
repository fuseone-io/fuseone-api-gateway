// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// apiAt is an API named name on context, one flow of uri and methods.
func (f *adhesionFixture) apiAt(name, context, uri, methods string) *model.ApiDefinition {
	f.t.Helper()
	d := &model.ApiDefinition{Name: name, SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"` + name + `","context_path":"` + context + `","endpoint":{"nodes":{"backend:80":1}},` +
			`"flows":[{"id":"f1","name":"f1","entrypoint":{"uri":"` + uri + `","methods":` + methods + `},"policies":[]}]}`)}
	f.must(f.defs.Create(f.ctx, d))
	return d
}

// overlapCodes are the codes of a refusal for an overlap: ErrRouteOverlap,
// or an adhesion refused.
func overlapCodes(t *testing.T, err error) []string {
	t.Helper()
	var o *RouteOverlapError
	if errors.As(err, &o) && errors.Is(err, ErrRouteOverlap) {
		return codes(o.Blockers)
	}
	return refusedCodes(t, err)
}

func adheredOrders(t *testing.T, uri string) (*adhesionFixture, *model.ApiDefinition) {
	t.Helper()
	f := newAdhesionFixture(t, true)
	api := f.apiAt("orders", "/orders", uri, `["GET"]`)
	if _, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	return f, api
}

func TestAnotherAPIsDeploymentOverAnAdheredAPIIsRefused(t *testing.T) {
	for _, c := range []struct{ own, context, uri, methods string }{
		{"/list", "/orders", "/*", `["GET"]`},       // broader
		{"/list", "/orders", "/list", `[]`},         // equal
		{"/*", "/orders", "/admin/*", `["GET"]`},    // narrower
		{"/*", "/orders/admin", "/list", `["GET"]`}, // narrower, under another context
	} {
		f, _ := adheredOrders(t, c.own)
		before := f.routes()
		other := f.apiAt("shadow", c.context, c.uri, c.methods)
		_, err := f.svc.Deploy(f.ctx, other.ID, f.env, &f.admin)
		if got := overlapCodes(t, err); !slices.Equal(got, []string{BlockOverlappingRoute}) {
			t.Fatalf("%+v: %v", c, got)
		}
		if f.routes() != before {
			t.Fatalf("%+v: %d routes, want %d", c, f.routes(), before)
		}
		// The snapshot a promotion or a rollback deploys is checked alike.
		_, err = f.svc.DeploySnapshot(f.ctx, other.ID, f.env, &f.admin, other.Definition)
		if got := overlapCodes(t, err); !slices.Equal(got, []string{BlockOverlappingRoute}) {
			t.Fatalf("%+v snapshot: %v", c, got)
		}
	}
}

func TestRoutesApartFromAnAdheredAPIAreStillDeployed(t *testing.T) {
	f, _ := adheredOrders(t, "/list")
	for i, c := range []struct{ context, uri, methods string }{
		{"/orders", "/*", `["DELETE"]`},
		{"/orders", "/list/more", `["GET"]`},
		{"/billing", "/*", `[]`},
	} {
		other := f.apiAt("apart-"+string(rune('a'+i)), c.context, c.uri, c.methods)
		if _, err := f.svc.Deploy(f.ctx, other.ID, f.env, &f.admin); err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	// In another environment the routes do not meet.
	stg := testdb.Env(t, f.pool, "stg")
	shadow := f.apiAt("shadow", "/orders", "/*", `[]`)
	if _, err := f.svc.Deploy(f.ctx, shadow.ID, stg, &f.admin); err != nil {
		t.Fatalf("another environment: %v", err)
	}
	if _, err := f.store.Put(f.ctx, stg, "routes", "catch-all", json.RawMessage(`{"id":"catch-all","uri":"/*"}`)); err != nil {
		t.Fatalf("another environment's route: %v", err)
	}
}

func TestAGenericWriteOverAnAdheredAPIIsRefused(t *testing.T) {
	f, _ := adheredOrders(t, "/list")
	for _, r := range []string{
		`{"id":"x","uri":"/orders/*","priority":10,"upstream":{"nodes":{"legacy:80":1}}}`,
		`{"id":"x","uri":"/orders/list","methods":["GET"],"upstream":{"nodes":{"legacy:80":1}}}`,
		`{"id":"x","uri":"/*","upstream":{"nodes":{"legacy:80":1}}}`,
	} {
		_, err := f.store.Put(f.ctx, f.env, "routes", "x", json.RawMessage(r))
		if got := overlapCodes(t, err); !slices.Equal(got, []string{BlockOverlappingRoute}) {
			t.Fatalf("%s: %v", r, err)
		}
	}
	if _, ok, _ := f.store.Get(f.ctx, f.env, "routes", "x"); ok {
		t.Fatal("the refused route was stored")
	}
	// A route apart is written.
	if _, err := f.store.Put(f.ctx, f.env, "routes", "y", json.RawMessage(`{"id":"y","uri":"/orders/*","methods":["DELETE"]}`)); err != nil {
		t.Fatalf("a route apart: %v", err)
	}
	// Nor can a route apart be moved over the API afterwards.
	_, err := f.store.Put(f.ctx, f.env, "routes", "y", json.RawMessage(`{"id":"y","uri":"/orders/*"}`))
	if got := overlapCodes(t, err); !slices.Equal(got, []string{BlockOverlappingRoute}) {
		t.Fatalf("moved over: %v", err)
	}
	// Narrower than an API on a prefix.
	g, _ := adheredOrders(t, "/*")
	_, err = g.store.Put(g.ctx, g.env, "routes", "m", json.RawMessage(`{"id":"m","uri":"/orders/manual/*"}`))
	if got := overlapCodes(t, err); !slices.Equal(got, []string{BlockOverlappingRoute}) {
		t.Fatalf("narrower: %v", err)
	}
}

// An import or a restore writes the whole environment: checked alike.
func TestAnImportOverAnAdheredAPIIsRefused(t *testing.T) {
	f, _ := adheredOrders(t, "/list")
	all := map[string]map[string]json.RawMessage{}
	for _, kind := range []string{"routes", "services"} {
		list, err := f.store.Entries(f.ctx, f.env, kind)
		f.must(err)
		all[kind] = map[string]json.RawMessage{}
		for _, e := range list {
			all[kind][e.ID] = e.Value
		}
	}
	all["routes"]["x"] = json.RawMessage(`{"id":"x","uri":"/orders/*"}`)
	before := f.routes()
	_, err := f.store.ReplaceAll(f.ctx, f.env, all)
	if got := overlapCodes(t, err); !slices.Equal(got, []string{BlockOverlappingRoute}) {
		t.Fatalf("import: %v", err)
	}
	if f.routes() != before {
		t.Fatalf("%d routes, want %d", f.routes(), before)
	}
}

func TestAnAPIDeployedBeforeAdheresOnlyWithoutOverlaps(t *testing.T) {
	f := newAdhesionFixture(t, true)
	api := f.apiAt("orders", "/orders", "/list", `["GET"]`)
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	_, err := f.store.Put(f.ctx, f.env, "routes", "catch-all", json.RawMessage(`{"id":"catch-all","uri":"/orders/*"}`))
	f.must(err)
	_, err = f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin)
	if got := refusedCodes(t, err); !slices.Equal(got, []string{BlockOverlappingRoute}) {
		t.Fatalf("codes %v", got)
	}
	if f.adhered(api.ID) || f.mode(api.ID) != model.AuthModeLegacy {
		t.Fatal("adhered over an overlap")
	}
	// Once the overlap is gone it adheres.
	_, err = f.store.Delete(f.ctx, f.env, "routes", "catch-all")
	f.must(err)
	if _, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
}

func TestTwoAdheredAPIsCannotOverlap(t *testing.T) {
	f, _ := adheredOrders(t, "/*")
	admin := f.apiAt("orders-admin", "/orders/admin", "/*", `["GET"]`)
	_, err := f.svc.Adhere(f.ctx, admin.ID, f.env, &f.admin)
	if got := refusedCodes(t, err); !slices.Equal(got, []string{BlockOverlappingRoute}) {
		t.Fatalf("codes %v", got)
	}
	if f.adhered(admin.ID) {
		t.Fatal("adhered")
	}
	// Narrower first: the broader one is refused.
	g, _ := adheredOrders(t, "/admin/*")
	all := g.apiAt("all-orders", "/orders", "/*", `["GET"]`)
	_, err = g.svc.Adhere(g.ctx, all.ID, g.env, &g.admin)
	if got := refusedCodes(t, err); !slices.Equal(got, []string{BlockOverlappingRoute}) {
		t.Fatalf("broader second: %v", got)
	}
	// Apart, both adhere.
	billing := f.apiAt("billing", "/billing", "/*", `["GET"]`)
	if _, err := f.svc.Adhere(f.ctx, billing.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
}

// Where no API adhered nothing changes: overlaps are the operator's.
func TestAnEnvironmentWithoutAdheredAPIsKeepsItsOverlaps(t *testing.T) {
	f := newAdhesionFixture(t, true)
	a := f.apiAt("a", "/orders", "/*", `[]`)
	b := f.apiAt("b", "/orders", "/list", `["GET"]`)
	for _, api := range []*model.ApiDefinition{a, b} {
		if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.store.Put(f.ctx, f.env, "routes", "x", json.RawMessage(`{"id":"x","uri":"/*","priority":10}`)); err != nil {
		t.Fatal(err)
	}
}

// An adhesion and another API's deployment over it, at once: one of them
// only commits, and what commits has no overlap.
func TestSimultaneousPublicationsLeaveNoOverlap(t *testing.T) {
	for i := 0; i < 8; i++ {
		f := newAdhesionFixture(t, true)
		orders := f.apiAt("orders", "/orders", "/list", `["GET"]`)
		shadow := f.apiAt("shadow", "/orders", "/*", `[]`)
		var wg sync.WaitGroup
		var adhereErr, deployErr error
		wg.Add(2)
		go func() { defer wg.Done(); _, adhereErr = f.svc.Adhere(f.ctx, orders.ID, f.env, &f.admin) }()
		go func() { defer wg.Done(); _, deployErr = f.svc.Deploy(f.ctx, shadow.ID, f.env, &f.admin) }()
		wg.Wait()
		if adhereErr == nil && deployErr == nil {
			t.Fatalf("run %d: both committed", i)
		}
		if adhereErr != nil && deployErr != nil {
			t.Fatalf("run %d: both refused: %v; %v", i, adhereErr, deployErr)
		}
		tx, err := f.pool.Begin(f.ctx)
		f.must(err)
		err = f.svc.CheckAdheredAPIs(f.ctx, tx, f.env)
		_ = tx.Rollback(context.Background())
		if err != nil {
			t.Fatalf("run %d: committed an overlap: %v", i, err)
		}
	}
}

// Through the gateway resources API: a write to a route bound to plans
// and a write that overlaps one are conflicts, said without the store's
// words.
func TestGatewayResourceWritesOverPlansAreConflicts(t *testing.T) {
	f, api := adheredOrders(t, "/list")
	d, err := f.deps.GetByAPIAndEnv(f.ctx, api.ID, f.env)
	f.must(err)
	var ids []string
	if d == nil || json.Unmarshal(d.RouteIDs, &ids) != nil || len(ids) != 1 {
		t.Fatalf("deployment %+v", d)
	}
	client := NewStoreAdminClient(f.store, f.env, nil, zap.NewNop())
	for _, c := range []struct{ id, body, code string }{
		{ids[0], `{"uri":"/orders/list","upstream":{"nodes":{"legacy:80":1}}}`, "ROUTE_BOUND_TO_PLANS"},
		{"x", `{"uri":"/orders/*","upstream":{"nodes":{"legacy:80":1}}}`, "OVERLAPPING_ROUTE"},
	} {
		_, _, err := client.WriteResource(f.ctx, "PUT", "routes", c.id, json.RawMessage(c.body))
		var g *GatewayError
		if !errors.As(err, &g) || g.Status != 409 || g.Code != c.code {
			t.Fatalf("%s: %v", c.id, err)
		}
		for _, word := range []string{"plan_binding", "check_violation", "SQLSTATE", "constraint", "gateway_resources"} {
			if strings.Contains(g.Message, word) {
				t.Fatalf("%s: message %q says %q", c.id, g.Message, word)
			}
		}
	}
}

var _ = uuid.Nil
