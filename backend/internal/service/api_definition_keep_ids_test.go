// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// A definition sent by slug keeps the IDs a deployment gave the stored one
// where it has none, matched by flow id, and nothing else.
func TestKeepPublishedIDs(t *testing.T) {
	const stored = `{"serviceId":"svc","flows":[
		{"id":"list","routeIds":{"path":"r1"},"routeId":"r1"},
		{"id":"create","routeIds":{"path":"r2"},"routeId":"r2"},
		{"id":"twin","routeId":"r3"},{"id":"twin","routeId":"r4"},
		{"routeId":"r5"}]}`
	for _, tc := range []struct {
		name, stored, sent, want string
	}{
		{"IDs left out are kept", stored,
			`{"flows":[{"id":"create"},{"id":"list","path":"/l"}]}`,
			`{"serviceId":"svc","flows":[{"id":"create","routeIds":{"path":"r2"},"routeId":"r2"},{"id":"list","path":"/l","routeIds":{"path":"r1"},"routeId":"r1"}]}`},
		{"null is left out", stored,
			`{"serviceId":null,"flows":[{"id":"list","routeId":null}]}`,
			`{"serviceId":"svc","flows":[{"id":"list","routeIds":{"path":"r1"},"routeId":"r1"}]}`},
		{"what the client sends wins", stored,
			`{"serviceId":"mine","flows":[{"id":"list","routeId":"own","routeIds":{}}]}`,
			`{"serviceId":"mine","flows":[{"id":"list","routeId":"own","routeIds":{}}]}`},
		{"a new flow gets nothing", stored,
			`{"flows":[{"id":"other"}]}`,
			`{"serviceId":"svc","flows":[{"id":"other"}]}`},
		{"a flow id stored twice gives nothing", stored,
			`{"flows":[{"id":"twin"}]}`,
			`{"serviceId":"svc","flows":[{"id":"twin"}]}`},
		{"a flow id sent twice gets nothing", stored,
			`{"flows":[{"id":"list"},{"id":"list"}]}`,
			`{"serviceId":"svc","flows":[{"id":"list"},{"id":"list"}]}`},
		{"a flow without an id gets nothing", stored,
			`{"flows":[{"path":"/x"}]}`,
			`{"serviceId":"svc","flows":[{"path":"/x"}]}`},
		{"numbers keep their precision", stored,
			`{"timeout":9007199254740993,"flows":[{"id":"list","weight":1.50}]}`,
			`{"serviceId":"svc","timeout":9007199254740993,"flows":[{"id":"list","weight":1.50,"routeIds":{"path":"r1"},"routeId":"r1"}]}`},
		{"never deployed", `{"flows":[{"id":"list"}]}`, `{"flows":[{"id":"list"}]}`, `{"flows":[{"id":"list"}]}`},
		{"flows not a list", stored, `{"flows":{"id":"list"}}`, `{"serviceId":"svc","flows":{"id":"list"}}`},
	} {
		got, err := keepPublishedIDs(json.RawMessage(tc.stored), json.RawMessage(tc.sent))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !sameJSON(t, got, tc.want) {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
		// Decoding into float64 would round both; the text must not.
		for _, n := range []string{"9007199254740993", "1.50"} {
			if strings.Contains(tc.sent, n) && !strings.Contains(string(got), n) {
				t.Errorf("%s: %s became %s", tc.name, n, got)
			}
		}
	}

	// Nothing kept: the bytes sent are stored as sent.
	sent := `{"flows":[ {"id":"x"} ]}`
	if got, _ := keepPublishedIDs(json.RawMessage(`{"flows":[]}`), json.RawMessage(sent)); string(got) != sent {
		t.Errorf("rewrote a definition it kept nothing in: %s", got)
	}
}

func sameJSON(t *testing.T, a json.RawMessage, b string) bool {
	t.Helper()
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		t.Fatalf("not JSON: %s / %s", a, b)
	}
	return reflect.DeepEqual(x, y)
}
