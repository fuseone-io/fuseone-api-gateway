// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
)

// wafProfileKind is the gateway resource kind of WAF profiles.
const wafProfileKind = "waf_profiles"

// NewWafProfileHandler manages WAF profiles: how fuseone-gw's web
// application firewall inspects the routes and services each one names.
// Platform flows bind one with a "waf" entry among their plugins.
func NewWafProfileHandler(store FlowStore, envOf func(context.Context, uuid.UUID) (uuid.UUID, error), audit Auditor) *GatewayOnlyHandler {
	h := &GatewayOnlyHandler{store: store, envOf: envOf, audit: audit,
		kind: wafProfileKind, noun: "WAF profile", validate: validateWafProfile}
	h.conflict = h.wafProfileConflict
	h.inUse = h.wafProfileInUse
	return h
}

// wafGroups are the Core Rule Set groups a profile may leave out: the
// attack ones, not those that set up, score and report (gateway/src/waf.rs).
var wafGroups = []int{911, 913, 920, 921, 922, 930, 931, 932, 933, 934, 941, 942, 943, 944,
	950, 951, 952, 953, 954, 955, 956}

// wafMaxBodyLimit is the most request body a profile inspects: 64 MiB.
const wafMaxBodyLimit = 64 << 20

var wafRuleRange = regexp.MustCompile(`^[0-9]+(-[0-9]+)?$`)

// validateWafProfile checks a profile as fuseone-gw reads and compiles it
// (gateway/tests/contract/waf_profiles.json); it returns it with its id set.
func validateWafProfile(id string, body []byte) (json.RawMessage, error) {
	if !flowID.MatchString(id) {
		return nil, fmt.Errorf("id must be 1-64 letters, digits, '.', '_' or '-'")
	}
	var p map[string]any
	if err := json.Unmarshal(body, &p); err != nil || p == nil {
		return nil, fmt.Errorf("a WAF profile is a JSON object")
	}
	for _, field := range []string{"name", "desc", "directives"} {
		if v, ok := p[field]; ok && v != nil {
			if _, isStr := v.(string); !isStr {
				return nil, fmt.Errorf("%s must be text", field)
			}
		}
	}
	if v, ok := p["mode"]; ok && v != nil && v != "detect" && v != "block" {
		return nil, fmt.Errorf(`mode must be "detect" or "block"`)
	}
	integer := func(field string, lo, hi float64) error {
		v, ok := p[field]
		if !ok || v == nil {
			return nil
		}
		n, isNum := v.(float64)
		if !isNum || n != math.Trunc(n) || n < lo || n > hi {
			return fmt.Errorf("%s must be an integer from %.0f to %.0f", field, lo, hi)
		}
		return nil
	}
	if err := integer("paranoia_level", 1, 4); err != nil {
		return nil, err
	}
	if err := integer("body_limit", 1, wafMaxBodyLimit); err != nil {
		return nil, err
	}
	if v, ok := p["response"]; ok {
		if _, isBool := v.(bool); !isBool {
			return nil, fmt.Errorf("response must be true or false")
		}
	}
	list := func(field string, ok func(any) bool) error {
		v, present := p[field]
		if !present {
			return nil
		}
		items, isList := v.([]any)
		if !isList {
			return fmt.Errorf("%s must be a list", field)
		}
		seen := map[any]bool{}
		for _, item := range items {
			if !ok(item) {
				return fmt.Errorf("%s: invalid entry %v", field, item)
			}
			if seen[item] {
				return fmt.Errorf("%s: %v is listed twice", field, item)
			}
			seen[item] = true
		}
		return nil
	}
	if err := list("exclude", func(v any) bool {
		n, isNum := v.(float64)
		return isNum && slices.Contains(wafGroups, int(n)) && n == math.Trunc(n)
	}); err != nil {
		return nil, fmt.Errorf("%w (Core Rule Set attack groups: 911, 913, 920-922, 930-934, 941-944, 950-956)", err)
	}
	if err := list("remove_rules", func(v any) bool {
		s, isStr := v.(string)
		return isStr && wafRuleRange.MatchString(s)
	}); err != nil {
		return nil, fmt.Errorf("%w (a rule id or a range of ids)", err)
	}
	nonEmpty := func(v any) bool { s, isStr := v.(string); return isStr && s != "" }
	for _, field := range []string{"routes", "services"} {
		if err := list(field, nonEmpty); err != nil {
			return nil, err
		}
	}
	if d, ok := p["directives"].(string); ok {
		for _, line := range strings.Split(d, "\n") {
			w := strings.TrimLeft(line, " \t\r")
			if len(w) >= 7 && strings.EqualFold(w[:7], "include") {
				return nil, fmt.Errorf("directives: Include is not allowed")
			}
		}
	}
	p["id"] = id
	return json.Marshal(p)
}

// wafNames are the routes and services a stored profile names.
type wafNames struct {
	ID       string   `json:"id"`
	Routes   []string `json:"routes"`
	Services []string `json:"services"`
}

// wafProfileConflict refuses a profile naming a route or service another
// one names: fuseone-gw would not serve such a route.
func (h *GatewayOnlyHandler) wafProfileConflict(ctx context.Context, env uuid.UUID, id string, value json.RawMessage) error {
	var mine wafNames
	_ = json.Unmarshal(value, &mine)
	others, err := h.store.List(ctx, env, wafProfileKind)
	if err != nil {
		return err
	}
	for _, raw := range others {
		var other wafNames
		if json.Unmarshal(raw, &other) != nil || other.ID == id {
			continue
		}
		for _, r := range mine.Routes {
			if slices.Contains(other.Routes, r) {
				return fmt.Errorf("route %s is already in WAF profile %s", r, other.ID)
			}
		}
		for _, s := range mine.Services {
			if slices.Contains(other.Services, s) {
				return fmt.Errorf("service %s is already in WAF profile %s", s, other.ID)
			}
		}
	}
	return nil
}

// wafProfileInUse names the platform flow binding the profile, if any.
func (h *GatewayOnlyHandler) wafProfileInUse(ctx context.Context, env uuid.UUID, id string) (string, error) {
	flows, err := h.store.List(ctx, env, platformFlowKind)
	if err != nil {
		return "", err
	}
	for _, raw := range flows {
		var flow struct {
			ID      string `json:"id"`
			Plugins struct {
				Waf *struct {
					Profile string `json:"profile"`
				} `json:"waf"`
			} `json:"plugins"`
		}
		if json.Unmarshal(raw, &flow) == nil && flow.Plugins.Waf != nil && flow.Plugins.Waf.Profile == id {
			return fmt.Sprintf("platform flow %s binds this WAF profile", flow.ID), nil
		}
	}
	return "", nil
}
