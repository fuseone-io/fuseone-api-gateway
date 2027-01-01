// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// [A09] A plan's rules are refused before anything is published.
func TestPlanRulesAreRefusedBeforePublishing(t *testing.T) {
	for name, tc := range map[string]struct{ draft, field string }{
		"unknown field":         {`{"flows":[],"extra":1}`, "draft"},
		"filter without rules":  {`{"filter":{"mode":"allow","rules":[]}}`, "filter.rules"},
		"filter bad mode":       {`{"filter":{"mode":"open","rules":[{"id":"r","paths":["/"]}]}}`, "filter.mode"},
		"rule without path":     {`{"filter":{"mode":"allow","rules":[{"id":"r","paths":[]}]}}`, "filter.rules[0].paths"},
		"wildcard mid path":     {`{"filter":{"mode":"allow","rules":[{"id":"r","paths":["/a*/b"]}]}}`, "filter.rules[0].paths"},
		"dot segment":           {`{"filter":{"mode":"allow","rules":[{"id":"r","paths":["/a/../b"]}]}}`, "filter.rules[0].paths"},
		"query in path":         {`{"filter":{"mode":"allow","rules":[{"id":"r","paths":["/a?x=1"]}]}}`, "filter.rules[0].paths"},
		"encoded path":          {`{"filter":{"mode":"allow","rules":[{"id":"r","paths":["/a%2Fb"]}]}}`, "filter.rules[0].paths"},
		"unknown method":        {`{"filter":{"mode":"allow","rules":[{"id":"r","methods":["get"],"paths":["/"]}]}}`, "filter.rules[0].methods"},
		"flow without id":       {`{"flows":[{"request":[]}]}`, "flows[0]"},
		"repeated id":           {`{"flows":[{"id":"f","request":[]},{"id":"f","request":[]}]}`, "flows[1]"},
		"id shared with a rule": {`{"filter":{"mode":"allow","rules":[{"id":"x","paths":["/"]}]},"flows":[{"id":"x"}]}`, "flows[0]"},
		"unknown policy":        {`{"flows":[{"id":"f","request":[{"id":"p","name":"mocking","config":{}}]}]}`, "flows[0].request[0].name"},
		"concurrent auth": {`{"flows":[{"id":"f","request":[{"id":"p","name":"key-auth","config":{}}]}]}`,
			"flows[0].request[0].name"},
		"wrong phase": {`{"flows":[{"id":"f","response":[{"id":"p","name":"limit-count","config":{"count":1,"time_window":1}}]}]}`,
			"flows[0].response[0].name"},
		"policy without config": {`{"flows":[{"id":"f","request":[{"id":"p","name":"limit-req"}]}]}`, "flows[0].request[0].config"},
		"shared counter group": {`{"flows":[{"id":"f","request":[{"id":"p","name":"limit-count","config":{"count":1,"time_window":1,"group":"g"}}]}]}`,
			"flows[0].request[0].config.group"},
		"counter key": {`{"flows":[{"id":"f","request":[{"id":"p","name":"limit-req","config":{"rate":1,"burst":1,"key":"remote_addr"}}]}]}`,
			"flows[0].request[0].config.key"},
		"rewrite beyond headers": {`{"flows":[{"id":"f","request":[{"id":"p","name":"proxy-rewrite","config":{"uri":"/x"}}]}]}`,
			"flows[0].request[0].config.uri"},
		"inner filter empty": {`{"flows":[{"id":"f","request":[{"id":"p","name":"resource-filtering","config":{"mode":"deny","rules":[]}}]}]}`,
			"flows[0].request[0].config.rules"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := ParsePlanRules([]byte(tc.draft))
			var inv *PlanInvalidError
			if !errors.As(err, &inv) {
				t.Fatalf("want a refusal of %s, got %v", tc.field, err)
			}
			if inv.Field != tc.field {
				t.Fatalf("refused %s (%s), want %s", inv.Field, inv.Reason, tc.field)
			}
		})
	}
}

// [A10] Equal rules have equal bytes and hash, whatever the key order and
// spacing; numbers keep every digit.
func TestPlanRulesHaveOneCanonicalForm(t *testing.T) {
	a := `{"flows":[{"id":"f","request":[{"id":"p","name":"limit-count","config":{"time_window":60,"count":12345678901234567890}}]}],
		"filter":{"mode":"allow","rules":[{"id":"r","methods":["GET"],"paths":["/orders/*"]}]}}`
	b := `{"filter":{"rules":[{"paths":["/orders/*"],"methods":["GET"],"id":"r"}],"mode":"allow"},
		"flows":[{"request":[{"config":{"count":12345678901234567890,"time_window":60},"name":"limit-count","id":"p"}],"id":"f"}]}`
	ca, ha, err := ParsePlanRules([]byte(a))
	if err != nil {
		t.Fatal(err)
	}
	cb, hb, err := ParsePlanRules([]byte(b))
	if err != nil {
		t.Fatal(err)
	}
	if string(ca) != string(cb) || ha != hb {
		t.Fatalf("two forms:\n%s\n%s", ca, cb)
	}
	if !strings.Contains(string(ca), "12345678901234567890") {
		t.Fatalf("number rounded: %s", ca)
	}
	empty, _, err := ParsePlanRules(nil)
	if err != nil || string(empty) != `{"flows":[]}` {
		t.Fatalf("empty draft: %s %v", empty, err)
	}
}

// A plan's quota answers 429 when it is exceeded, unless the policy says
// otherwise: the default is written into the canonical form, so the frozen
// revision carries it. 503 stays the gateway's answer for unavailability
// and the default of limit-count outside plans.
func TestAPlanQuotaAnswers429UnlessItSaysOtherwise(t *testing.T) {
	rules := func(config string) string {
		return `{"flows":[{"id":"f","request":[{"id":"p","name":"limit-count","config":` + config + `}]}]}`
	}
	code := func(raw string) any {
		t.Helper()
		canonical, _, err := ParsePlanRules([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		var r struct {
			Flows []struct {
				Request []struct{ Config map[string]any }
			}
		}
		if err := json.Unmarshal(canonical, &r); err != nil {
			t.Fatal(err)
		}
		again, _, err := ParsePlanRules(canonical)
		if err != nil || string(again) != string(canonical) {
			t.Fatalf("canonical form not stable: %s / %s %v", canonical, again, err)
		}
		return r.Flows[0].Request[0].Config["rejected_code"]
	}
	if got := code(rules(`{"count":5,"time_window":60}`)); got != float64(429) {
		t.Errorf("omitted: rejected_code %v, want 429", got)
	}
	if got := code(rules(`{"count":5,"time_window":60,"rejected_code":503}`)); got != float64(503) {
		t.Errorf("explicit: rejected_code %v, want 503", got)
	}
	req := `{"flows":[{"id":"f","request":[{"id":"p","name":"limit-req","config":{"rate":1,"burst":0}}]}]}`
	canonical, _, err := ParsePlanRules([]byte(req))
	if err != nil || strings.Contains(string(canonical), "rejected_code") {
		t.Errorf("limit-req changed: %s %v", canonical, err)
	}
	for _, bad := range []string{`"429"`, `199`, `600`, `42.9`} {
		if _, _, err := ParsePlanRules([]byte(rules(`{"count":5,"time_window":60,"rejected_code":` + bad + `}`))); err == nil {
			t.Errorf("rejected_code %s accepted", bad)
		}
	}
}

// The key comes in apikey for now, the header the Try-It panel sends;
// reserved headers are never a key's.
func TestKeyHeaders(t *testing.T) {
	if err := ValidKeyHeader("apikey"); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"authorization", "cookie", "x-forwarded-for", "x-fuseone-plan", "cf-ray", "Apikey", "x-api-key", ""} {
		if ValidKeyHeader(h) == nil {
			t.Errorf("%q accepted", h)
		}
	}
	if !strings.Contains(ValidKeyHeader("x-api-key").Error(), "Try-It") {
		t.Error("the refusal of another header does not say why")
	}
	if !strings.Contains(ValidKeyHeader("authorization").Error(), "reserved") {
		t.Error("authorization is not refused as reserved")
	}
}
