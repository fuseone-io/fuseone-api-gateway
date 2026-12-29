// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"encoding/json"
	"strings"
	"testing"
)

// The API names the gateway IDs an API, a deployment and an event API
// hold without the older gateway's prefix, and an environment carries
// none of its connection fields.
func TestAPIFieldsCarryNoLegacyNames(t *testing.T) {
	svc := "svc-1"
	ids := json.RawMessage(`["r1"]`)
	for name, tc := range map[string]struct {
		value any
		want  []string
	}{
		"api definition": {&ApiDefinition{ServiceID: &svc, RouteIDs: ids}, []string{`"service_id":"svc-1"`, `"route_ids":["r1"]`}},
		"deployment":     {&ApiDeployment{ServiceID: &svc, RouteIDs: ids}, []string{`"service_id":"svc-1"`, `"route_ids":["r1"]`}},
		"event api":      {&EventApi{Plugins: json.RawMessage(`{}`), Deployments: []EventApiDeployment{{RouteIDs: ids}}}, []string{`"route_ids":["r1"]`, `"plugins":{}`}},
		"environment":    {&Environment{MetricsURL: "http://gw:9091"}, []string{`"metrics_url":"http://gw:9091"`}},
	} {
		raw, err := json.Marshal(tc.value)
		if err != nil {
			t.Fatal(err)
		}
		s := string(raw)
		for _, w := range tc.want {
			if !strings.Contains(s, w) {
				t.Errorf("%s: %s lacks %s", name, s, w)
			}
		}
		for _, gone := range []string{"apisix", "admin_url", "control_url", "api_key"} {
			if strings.Contains(s, gone) {
				t.Errorf("%s: %s still carries %s", name, s, gone)
			}
		}
	}
}
