// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"slices"
	"testing"
)

// overlapView is an environment with one route of the API, own, and the
// other routes given; services by id.
func overlapView(own string, others map[string]string, services map[string]string) map[string]map[string]string {
	r := map[string]map[string]string{"routes": {"own": own}, "services": {}}
	for id, v := range others {
		r["routes"][id] = v
	}
	for id, v := range services {
		r["services"][id] = v
	}
	return r
}

const ownList = `{"id":"own","uri":"/orders/list","hosts":["api.example"],"methods":["GET"],` +
	`"service_id":"svc","labels":{"_fuseone_api":"svc"}}`

const ownPrefix = `{"id":"own","uri":"/orders/*","hosts":["api.example"],"methods":["GET"],` +
	`"service_id":"svc","labels":{"_fuseone_api":"svc"}}`

// Whether the route is new there or the API was deployed before, whoever
// wrote the other route, a route another call could be routed by in place
// of the API's is refused: the router picks one route per call, and its
// priority, or a longer path, decides which.
func TestARouteThatCanServeACallOfTheAPIIsAnOverlap(t *testing.T) {
	cases := []struct{ own, other string }{
		// broader
		{ownList, `{"id":"x","uri":"/orders/*"}`},
		{ownList, `{"id":"x","uris":["/billing","/*"]}`},
		{ownList, `{"id":"x","uri":"/orders/*","priority":10}`},
		{ownList, `{"id":"x","uri":"/orders/:id"}`},
		{ownList, `{"id":"x","uri":"/orders/l*"}`},
		{ownList, `{"id":"x","uri":"/*path"}`},
		// equal
		{ownList, `{"id":"x","uri":"/orders/list"}`},
		{ownList, `{"id":"x","uri":"/orders/list","methods":["get","POST"]}`},
		// narrower
		{ownPrefix, `{"id":"x","uri":"/orders/admin/*"}`},
		{ownPrefix, `{"id":"x","uri":"/orders/manual"}`},
		{ownPrefix, `{"id":"x","uri":"/orders/"}`},
		{ownPrefix, `{"id":"x","uri":"/orders/:id/items"}`},
		// hosts in common
		{ownList, `{"id":"x","uri":"/orders/*","hosts":["*.example"]}`},
		{ownList, `{"id":"x","uri":"/orders/*","host":"API.example"}`},
		// any '*' starts a suffix, as the router reads it: '*' alone is
		// any host
		{ownList, `{"id":"x","uri":"/orders/*","hosts":["*"]}`},
		{ownList, `{"id":"x","uri":"/orders/*","hosts":["*example"]}`},
		{ownList, `{"id":"x","uri":"/orders/*","hosts":["*.EXAMPLE"]}`},
		// no path at all: nothing tells it apart
		{ownList, `{"id":"x","hosts":["api.example"]}`},
	}
	for _, c := range cases {
		for _, newAPI := range []bool{true, false} {
			v := view(overlapView(c.own, map[string]string{"x": c.other}, nil))
			if got := codes(verifyAdhesion(v, "svc", newAPI)); !slices.Equal(got, []string{BlockOverlappingRoute}) {
				t.Errorf("%s beside %s (new %v): %v", c.other, c.own, newAPI, got)
			}
		}
		v := view(overlapView(c.own, map[string]string{"x": c.other}, nil))
		if got := codes(verifyAPI(v, "svc", false)); !slices.Equal(got, []string{BlockOverlappingRoute}) {
			t.Errorf("%s beside %s, adhered: %v", c.other, c.own, got)
		}
	}
}

func TestRoutesTheRouterTellsApartAreNoOverlap(t *testing.T) {
	cases := []struct{ own, other string }{
		{ownList, `{"id":"x","uri":"/billing/*"}`},
		{ownList, `{"id":"x","uri":"/orders/list/more"}`},
		{ownList, `{"id":"x","uri":"/orders/lis"}`},
		{ownList, `{"id":"x","uri":"/orders/*","methods":["DELETE"]}`},
		{ownList, `{"id":"x","uri":"/orders/*","hosts":["other.example"]}`},
		{ownList, `{"id":"x","uri":"/orders/*","hosts":["*.api.example"]}`},
		{ownList, `{"id":"x","uri":"/orders/*","hosts":["*api.example"]}`},
		{ownList, `{"id":"x","uri":"/orders/*","service_id":"elsewhere"}`},
		{ownPrefix, `{"id":"x","uri":"/order"}`},
		{ownPrefix, `{"id":"x","uri":"/ordersx/*"}`},
	}
	services := map[string]string{"elsewhere": `{"id":"elsewhere","hosts":["other.example"]}`}
	for _, c := range cases {
		v := view(overlapView(c.own, map[string]string{"x": c.other}, services))
		if bs := verifyAdhesion(v, "svc", true); len(bs) != 0 {
			t.Errorf("%s beside %s: %v", c.other, c.own, bs)
		}
	}
}

// A route without hosts of its own serves its service's hosts.
func TestAnOverlapReadsTheHostsOfTheRoutesServices(t *testing.T) {
	ownNoHosts := `{"id":"own","uri":"/orders/list","service_id":"svc","labels":{"_fuseone_api":"svc"}}`
	services := map[string]string{
		"svc":   `{"id":"svc","hosts":["api.example"],"upstream":{"nodes":{"backend:80":1}}}`,
		"other": `{"id":"other","hosts":["other.example"]}`,
		"same":  `{"id":"same","hosts":["api.example"]}`,
	}
	apart := view(overlapView(ownNoHosts, map[string]string{"x": `{"id":"x","uri":"/orders/*","hosts":["other.example"]}`}, services))
	if bs := verifyAdhesion(apart, "svc", false); len(bs) != 0 {
		t.Errorf("hosts apart: %v", bs)
	}
	apart = view(overlapView(ownNoHosts, map[string]string{"x": `{"id":"x","uri":"/orders/*","service_id":"other"}`}, services))
	if bs := verifyAdhesion(apart, "svc", false); len(bs) != 0 {
		t.Errorf("service hosts apart: %v", bs)
	}
	shared := view(overlapView(ownNoHosts, map[string]string{"x": `{"id":"x","uri":"/orders/*","service_id":"same"}`}, services))
	if got := codes(verifyAdhesion(shared, "svc", false)); !slices.Equal(got, []string{BlockOverlappingRoute}) {
		t.Errorf("service hosts in common: %v", got)
	}
}

// Routes of the same API may overlap: the same plans decide each call.
// Two APIs that adhered may not.
func TestOverlapsAreBetweenAPIs(t *testing.T) {
	v := view(overlapView(ownPrefix, map[string]string{
		"own2": `{"id":"own2","uri":"/orders/list","service_id":"svc","labels":{"_fuseone_api":"svc"}}`,
	}, nil))
	if bs := verifyAdhesion(v, "svc", false); len(bs) != 0 {
		t.Errorf("own routes: %v", bs)
	}
	v = view(overlapView(ownPrefix, map[string]string{
		"b": `{"id":"b","uri":"/orders/admin/*","service_id":"svc-b","labels":{"_fuseone_api":"svc-b"},` +
			`"plan_binding":{"api_id":"6f1f7a52-2b1c-4c38-9f0e-3c8f0e2d9a11"}}`,
	}, nil))
	got := verifyAdhesion(v, "svc", false)
	if !slices.Equal(codes(got), []string{BlockOverlappingRoute}) || got[0].Resource != "routes/b" {
		t.Errorf("another adhered API: %+v", got)
	}
}

// Each overlapping route is named once, whatever the number of routes it
// overlaps.
func TestEachOverlappingRouteIsNamedOnce(t *testing.T) {
	v := view(overlapView(ownPrefix, map[string]string{
		"own2": `{"id":"own2","uri":"/orders/list","service_id":"svc","labels":{"_fuseone_api":"svc"}}`,
		"x":    `{"id":"x","uri":"/*"}`,
		"y":    `{"id":"y","uri":"/orders/list","methods":["GET"]}`,
	}, nil))
	got := verifyAdhesion(v, "svc", false)
	var names []string
	for _, b := range got {
		names = append(names, b.Resource)
	}
	if !slices.Equal(names, []string{"routes/x", "routes/y"}) {
		t.Errorf("%v", names)
	}
	raw, _ := json.Marshal(got)
	if len(raw) == 0 {
		t.Fatal()
	}
}
