// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
)

// On the FuseOne Gateway, global policies are platform flows: a pre flow
// with no condition runs where a global rule does (before the route's
// plugins, phase by phase, on every route), and flows are what the console
// manages. Global rules are converted once; the data plane still reads any
// left in a snapshot.

// SystemFlowID is the platform's own flow (request id, metrics, tracing).
const SystemFlowID = SystemGlobalRuleID

const (
	// SystemFlowPriority runs the platform's flow before every other.
	SystemFlowPriority = 1<<53 - 1
	// GlobalRuleFlowPriority runs converted global rules right after it,
	// before the flows made in the console: where global rules ran.
	GlobalRuleFlowPriority = SystemFlowPriority - 1
)

// FlowBatcher applies writes as one revision (repository.GatewayConfigRepository).
type FlowBatcher interface {
	Batch(ctx context.Context, env uuid.UUID, plan func(repository.BatchReader) ([]repository.Write, error)) (int64, error)
}

var notFlowID = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

// GlobalRuleFlowID is the id of the flow a global rule becomes.
func GlobalRuleFlowID(rule string) string {
	if rule == SystemGlobalRuleID {
		return SystemFlowID
	}
	id := "global-" + notFlowID.ReplaceAllString(rule, "-")
	if len(id) > 64 {
		id = id[:64]
	}
	return id
}

// SystemFlow is the platform's flow with these plugins.
func SystemFlow(plugins map[string]any) json.RawMessage {
	v, _ := json.Marshal(map[string]any{
		"id":       SystemFlowID,
		"name":     "FuseOne platform",
		"desc":     "Request ID, metrics and tracing on every route. Managed by the platform: tracing is set in Settings.",
		"stage":    "pre",
		"priority": SystemFlowPriority,
		"system":   true,
		"plugins":  plugins,
	})
	return v
}

// FlowFromGlobalRule is the unconditional pre flow that runs a global
// rule's plugins.
func FlowFromGlobalRule(rule string, value json.RawMessage) (json.RawMessage, error) {
	var r struct {
		Plugins map[string]any `json:"plugins"`
	}
	if err := json.Unmarshal(value, &r); err != nil {
		return nil, fmt.Errorf("global rule %s: %w", rule, err)
	}
	if r.Plugins == nil {
		r.Plugins = map[string]any{}
	}
	if rule == SystemGlobalRuleID {
		return SystemFlow(r.Plugins), nil
	}
	return json.Marshal(map[string]any{
		"id":                 GlobalRuleFlowID(rule),
		"source_global_rule": rule,
		"name":               "Global policy " + rule,
		"desc":               "Converted from the global policy " + rule + ": runs on every route.",
		"stage":              "pre",
		"priority":           GlobalRuleFlowPriority,
		"plugins":            r.Plugins,
	})
}

// A matching name alone is insufficient. The target can be an independent
// flow, or the result of sanitising or shortening another rule's id.
func checkFlowTarget(r repository.Reader, rule string, create bool) error {
	id := GlobalRuleFlowID(rule)
	existing, found, err := r.Get("platform_flows", id)
	if err != nil || !found {
		return err
	}
	var meta struct {
		Rule   string `json:"source_global_rule"`
		System bool   `json:"system"`
	}
	if !create && json.Unmarshal(existing, &meta) == nil {
		if rule == SystemGlobalRuleID && meta.System {
			return nil
		}
		if rule != SystemGlobalRuleID && rule != "" && meta.Rule == rule {
			return nil
		}
	}
	return refuse(http.StatusConflict, "platform flow %s already exists", id)
}

// Plan all targets before applying any writes, including collisions within
// this batch. A conflict leaves both the rules and existing flows intact.
func planRuleFlows(r repository.Reader, rules []repository.Entry, removeRules bool) ([]repository.Write, error) {
	writes := make([]repository.Write, 0, 2*len(rules))
	targets := make(map[string]string, len(rules))
	for _, e := range rules {
		id := GlobalRuleFlowID(e.ID)
		if other, ok := targets[id]; ok {
			return nil, fmt.Errorf("global rules %q and %q both map to %q", other, e.ID, id)
		}
		targets[id] = e.ID
		if err := checkFlowTarget(r, e.ID, false); err != nil {
			return nil, err
		}
		flow, err := FlowFromGlobalRule(e.ID, e.Value)
		if err != nil {
			return nil, err
		}
		if err := listsExist(flow, r); err != nil {
			return nil, err
		}
		writes = append(writes, repository.Write{Kind: "platform_flows", ID: id, Value: flow})
		if removeRules {
			writes = append(writes, repository.Write{Kind: "global_rules", ID: e.ID, Delete: true})
		}
	}
	return writes, nil
}

// GatewayImport converts the incoming global policies before publishing the
// imported resources. ReplaceAll clears legacy rules and preserves other flows.
type GatewayImport struct {
	*repository.GatewayConfigRepository
}

func (g GatewayImport) ReplaceAll(ctx context.Context, env uuid.UUID, all map[string]map[string]json.RawMessage) (int64, error) {
	rules := make([]repository.Entry, 0, len(all["global_rules"]))
	for id, v := range all["global_rules"] {
		rules = append(rules, repository.Entry{ID: id, Value: v})
	}
	all["global_rules"] = map[string]json.RawMessage{}
	return g.ReplaceAllWith(ctx, env, all, func(r repository.BatchReader) ([]repository.Write, error) {
		return planRuleFlows(r, rules, false)
	})
}

// ConvertGlobalRules turns an environment's global rules into platform
// flows, in one revision, so no data plane ever runs a rule and its flow
// together. Returns how many were converted.
func ConvertGlobalRules(ctx context.Context, store FlowBatcher, env uuid.UUID) (int, error) {
	n := 0
	_, err := store.Batch(ctx, env, func(r repository.BatchReader) ([]repository.Write, error) {
		rules, err := r.Entries("global_rules")
		if err != nil {
			return nil, err
		}
		n = len(rules)
		return planRuleFlows(r, rules, true)
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}
