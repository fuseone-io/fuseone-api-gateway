// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"os"
	"testing"
)

// The fixture is the route fuseone-gw's end-to-end test serves
// (gateway/tests/proxy.rs, event_api_route_*): both sides test one shape.
const eventAPIRouteFixture = "../../../gateway/tests/fixtures/event_api_route.json"

func TestEventAPIRouteCarriesTheGatewayKey(t *testing.T) {
	route := buildEventAPIRoute(routeCreateParams{
		name:       "event-api:orders:produce",
		uri:        "/events/orders/produce",
		methods:    []string{"POST"},
		upstream:   map[string]interface{}{"type": "roundrobin", "nodes": map[string]int{"event-gateway:8090": 1}},
		labels:     map[string]string{"_fuseone_event_api": "00000000-0000-0000-0000-000000000001", "_fuseone_managed_by": "event-api-deployer"},
		rewriteURI: "/topics/orders/produce",
		plugins: map[string]interface{}{
			"key-auth": map[string]interface{}{},
			// An Event API's own proxy-rewrite cannot drop the key.
			"proxy-rewrite": map[string]interface{}{"headers": map[string]interface{}{"remove": []string{EventGatewayKeyHeader}}},
		},
	})
	got, err := json.MarshalIndent(route, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(eventAPIRouteFixture)
	if err != nil {
		t.Fatal(err)
	}
	var g, w interface{}
	_ = json.Unmarshal(got, &g)
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	gb, _ := json.Marshal(g)
	wb, _ := json.Marshal(w)
	if string(gb) != string(wb) {
		t.Fatalf("route\n%s\nwant (%s)\n%s", got, eventAPIRouteFixture, want)
	}
}

func TestEventAPIRouteDoesNotShareThePluginsMap(t *testing.T) {
	user := map[string]interface{}{"key-auth": map[string]interface{}{}}
	buildEventAPIRoute(routeCreateParams{rewriteURI: "/topics/a/produce", plugins: user})
	if _, ok := user["proxy-rewrite"]; ok || len(user) != 1 {
		t.Fatalf("the Event API's plugins were changed: %v", user)
	}
}
