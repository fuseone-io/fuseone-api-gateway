// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"encoding/json"
	"testing"
)

func TestMarkOutdated(t *testing.T) {
	ea := EventApi{Slug: "orders", ContextPath: "/events", RestProduce: true,
		Plugins: json.RawMessage(`{"key-auth": {"hide_credentials": true}, "limit-count": {"count": 10}}`)}
	ea.Deployments = []EventApiDeployment{
		// The same settings, keys in another order.
		{Snapshot: json.RawMessage(`{"websocket_enabled": false, "sse_enabled": false, "rest_consume": false,
			"rest_produce": true, "plugins": {"limit-count": {"count": 10}, "key-auth": {"hide_credentials": true}},
			"context_path": "/events", "slug": "orders"}`)},
		// Another plugin configuration.
		{Snapshot: json.RawMessage(`{"slug": "orders", "context_path": "/events", "plugins": {"key-auth": {}},
			"rest_produce": true, "rest_consume": false, "sse_enabled": false, "websocket_enabled": false}`)},
		// Another protocol.
		{Snapshot: json.RawMessage(`{"slug": "orders", "context_path": "/events",
			"plugins": {"key-auth": {"hide_credentials": true}, "limit-count": {"count": 10}},
			"rest_produce": true, "rest_consume": false, "sse_enabled": true, "websocket_enabled": false}`)},
		// Unreadable: redeploying fixes it.
		{Snapshot: json.RawMessage(`not json`)},
	}
	ea.MarkOutdated()
	for i, want := range []bool{false, true, true, true} {
		if got := ea.Deployments[i].Outdated; got != want {
			t.Errorf("deployment %d: outdated %v, want %v", i, got, want)
		}
	}
	// No plugins stored reads as none.
	ea = EventApi{Slug: "a", Deployments: []EventApiDeployment{{Snapshot: json.RawMessage(`{"slug": "a", "context_path": "",
		"plugins": {}, "rest_produce": false, "rest_consume": false, "sse_enabled": false, "websocket_enabled": false}`)}}}
	ea.MarkOutdated()
	if ea.Deployments[0].Outdated {
		t.Fatal("no plugins and {} differ")
	}
}
