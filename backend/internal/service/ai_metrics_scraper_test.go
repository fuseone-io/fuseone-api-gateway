// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"fmt"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// fuseone-gw's token counters: labelled by route ID, instance, provider
// and model; deltas between scrapes, per model.
func TestProcessAIMetrics_FuseoneGw(t *testing.T) {
	resolver := NewRouteNameResolver(nil, zap.NewNop())
	resolver.setRoutes(map[string]string{"00000000000000000030": "Chat"})
	s := NewAIMetricsScraper(nil, nil, nil, resolver, zap.NewNop())
	scrape := func(prompt, completion, other int) {
		families, err := parseFamilies(strings.NewReader(fmt.Sprintf(`# TYPE fuseone_gw_llm_prompt_tokens_total counter
fuseone_gw_llm_prompt_tokens_total{route="00000000000000000030",node="primary",provider="openai",model="gpt-x"} %d
fuseone_gw_llm_prompt_tokens_total{route="00000000000000000030",node="backup",provider="anthropic",model="claude-x"} %d
# TYPE fuseone_gw_llm_completion_tokens_total counter
fuseone_gw_llm_completion_tokens_total{route="00000000000000000030",node="primary",provider="openai",model="gpt-x"} %d
`, prompt, other, completion)))
		if err != nil {
			t.Fatal(err)
		}
		s.processAIMetrics(families)
	}
	scrape(2, 1, 1)
	scrape(9, 6, 4)
	rows := s.buildRows()
	if len(rows) != 2 {
		t.Fatalf("rows: want 2, got %d: %+v", len(rows), rows)
	}
	for _, r := range rows {
		if r.RouteID != "00000000000000000030" || r.RouteName != "Chat" {
			t.Errorf("route: id %q name %q", r.RouteID, r.RouteName)
		}
		switch r.Model {
		case "gpt-x":
			if r.Provider != "openai" || r.PromptTokens != 7 || r.CompletionTokens != 5 {
				t.Errorf("gpt-x: %+v", r)
			}
		case "claude-x":
			if r.Provider != "anthropic" || r.PromptTokens != 3 || r.CompletionTokens != 0 {
				t.Errorf("claude-x: %+v", r)
			}
		default:
			t.Errorf("model %q", r.Model)
		}
	}
}

// The older gateway's token families are no longer read: a source still
// serving them counts nothing.
func TestProcessAIMetrics_OlderGatewayIsNotRead(t *testing.T) {
	s := NewAIMetricsScraper(nil, nil, nil, NewRouteNameResolver(nil, zap.NewNop()), zap.NewNop())
	for _, n := range []int{5, 9} {
		families, err := parseFamilies(strings.NewReader(fmt.Sprintf(`# TYPE apisix_ai_llm_prompt_tokens_total counter
apisix_ai_llm_prompt_tokens_total{route="chat",ai_provider="openai",ai_model="gpt-x",consumer="alice"} %[1]d
# TYPE apisix_ai_llm_completion_tokens_total counter
apisix_ai_llm_completion_tokens_total{route="chat",ai_provider="openai",ai_model="gpt-x",consumer="alice"} %[1]d
# TYPE apisix_ai_llm_requests_total counter
apisix_ai_llm_requests_total{route="chat",ai_provider="openai",ai_model="gpt-x",consumer="alice"} %[1]d
`, n)))
		if err != nil {
			t.Fatal(err)
		}
		s.processAIMetrics(families)
	}
	if rows := s.buildRows(); len(rows) != 0 {
		t.Errorf("rows from the older gateway: %+v", rows)
	}
}
