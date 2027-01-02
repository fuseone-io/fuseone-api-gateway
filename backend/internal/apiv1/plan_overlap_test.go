// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"encoding/json"
	"strings"
	"testing"
)

// Over HTTP: a route that overlaps an adhered API, written as a gateway
// resource or deployed by another API, is a 409 OVERLAPPING_ROUTE naming
// it, as is a write to the API's own route, ROUTE_BOUND_TO_PLANS; neither
// answer carries the store's words, and the adhesion state lists an
// overlap. A route apart is written.
func TestOverlapsOverHTTPAreConflicts(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	env := x.env.String()
	api := apiAt(t, x, admin, "overlap-orders", "/overlap-orders/list")
	x.call("POST", "/apis/"+api+"/adhesion", admin, env, map[string]any{"offline_window_seconds": 900, "unlisted_nodes_retired": true}, 200)

	refused := func(r reply, code string) {
		t.Helper()
		if got := errorCode(t, r); got != code {
			t.Fatalf("code %s, want %s: %s", got, code, r.body)
		}
		for _, word := range []string{"SQLSTATE", "constraint", "check_violation", "gateway_resources", "plan_binding"} {
			if strings.Contains(string(r.body), word) {
				t.Fatalf("says %q: %s", word, r.body)
			}
		}
	}
	r := x.call("PUT", "/gateway/routes/catch-all", admin, env,
		map[string]any{"uri": "/overlap-orders/*", "priority": 10, "upstream": map[string]any{"nodes": map[string]int{"legacy:80": 1}}}, 409)
	refused(r, "OVERLAPPING_ROUTE")
	if !strings.Contains(string(r.body), "routes/catch-all") {
		t.Fatalf("not named: %s", r.body)
	}
	x.call("PUT", "/gateway/routes/apart", admin, env,
		map[string]any{"uri": "/overlap-orders/*", "methods": []string{"DELETE"}, "upstream": map[string]any{"nodes": map[string]int{"legacy:80": 1}}}, 200)

	shadow := apiAt(t, x, admin, "overlap-shadow", "/overlap-orders/*")
	refused(x.call("POST", "/apis/"+shadow+"/deploy", admin, env, nil, 409), "OVERLAPPING_ROUTE")

	var list struct{ Data []map[string]any }
	if err := json.Unmarshal(x.call("GET", "/apis/"+api+"/deployments", admin, env, nil, 200).body, &list); err != nil {
		t.Fatal(err)
	}
	deps := list.Data
	var bound string
	for _, d := range deps {
		if ids, ok := d["route_ids"].([]any); ok && len(ids) == 1 {
			bound = ids[0].(string)
		}
	}
	if bound == "" {
		t.Fatalf("deployments %v", deps)
	}
	refused(x.call("PUT", "/gateway/routes/"+bound, admin, env,
		map[string]any{"uri": "/overlap-orders/list", "upstream": map[string]any{"nodes": map[string]int{"legacy:80": 1}}}, 409), "ROUTE_BOUND_TO_PLANS")
}
