// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// stubMatch are the fields a stub keeps of its route: what selects the
// route's traffic (and its identity, labels and binding).
var stubMatch = []string{"id", "name", "desc", "uri", "uris", "host", "hosts", "methods", "vars",
	"remote_addr", "remote_addrs", "priority", "status", "filter_func", "labels", "plan_binding"}

// stubPlugins are a second layer of a stub. A stub reaches nothing, so
// fuseone-gw, of any version, compiles it as a route in error ("no
// upstream") that stays in its router and answers each call with a plain
// 503 before any plugin runs; this fault-injection abort answers 503 with
// its body for a reader that would run a route's plugins without an
// upstream. Either way no gateway reaches the API's backend through it.
var stubPlugins = json.RawMessage(`{"fault-injection":{"abort":{"http_status":503,` +
	`"body":"{\"error_msg\":\"this API needs a gateway that enforces plans\"}"}}}`)

// PlanStub is what gateway_resources holds of a route bound to plans: it
// matches what route matches (with its service's hosts when it names none)
// and has no upstream, service or plugin config. A gateway that does not
// enforce plans, or a control plane that does not know them, serves it and
// answers 503 on it (see stubPlugins), so the route's traffic never falls
// through to a broader route. Values are kept as written.
func PlanStub(route, service json.RawMessage) (json.RawMessage, error) {
	var r map[string]json.RawMessage
	if err := json.Unmarshal(route, &r); err != nil || r == nil {
		return nil, fmt.Errorf("a bound route is a JSON object: %v", err)
	}
	stub := make(map[string]json.RawMessage, len(stubMatch)+1)
	for _, k := range stubMatch {
		if v, ok := r[k]; ok {
			stub[k] = v
		}
	}
	_, host := r["host"]
	_, hosts := r["hosts"]
	if !host && !hosts && len(service) > 0 {
		var s map[string]json.RawMessage
		if err := json.Unmarshal(service, &s); err != nil {
			return nil, fmt.Errorf("the route's service is a JSON object: %v", err)
		}
		for _, k := range []string{"host", "hosts"} {
			if v, ok := s[k]; ok {
				stub[k] = v
			}
		}
	}
	stub["plugins"] = stubPlugins
	return json.Marshal(stub)
}

// isPlanStub tells a stored stub from a route: it reaches nothing and
// answers with the stub's plugins alone.
func isPlanStub(value json.RawMessage) bool {
	var r map[string]json.RawMessage
	if json.Unmarshal(value, &r) != nil {
		return false
	}
	for _, k := range []string{"service_id", "upstream", "upstream_id", "plugin_config_id", "script"} {
		if _, ok := r[k]; ok {
			return false
		}
	}
	var got, want any
	return json.Unmarshal(r["plugins"], &got) == nil && json.Unmarshal(stubPlugins, &want) == nil &&
		bytes.Equal(mustJSON(got), mustJSON(want))
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// withBinding is route with its plan_binding replaced by binding.
func withBinding(route, binding json.RawMessage) (json.RawMessage, error) {
	var r map[string]json.RawMessage
	if err := json.Unmarshal(route, &r); err != nil || r == nil {
		return nil, fmt.Errorf("a bound route is a JSON object: %v", err)
	}
	r["plan_binding"] = binding
	return json.Marshal(r)
}
