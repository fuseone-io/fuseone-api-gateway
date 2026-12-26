// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
)

// A known source can outlive a route. If only a different environment
// still has that ID, the old counters are not named after its route.
func TestReviewKnownSourceDoesNotBorrowAnotherEnvironmentsRoute(t *testing.T) {
	for _, outage := range []bool{false, true} {
		t.Run(fmt.Sprintf("first_listing_failed=%t", outage), func(t *testing.T) {
			counter, url := routeSource(t, "stage-id")
			prod, admin, pc := newRoutesEnv(t, "prod", map[string]string{}, true)
			stage, _, sc := newRoutesEnv(t, "stage", map[string]string{"orders": "stage-id"}, false)
			prod.MetricsURL = url
			admin.down.Store(outage)
			r := NewRouteNameResolver(nil, zap.NewNop())
			r.SetEnvironments(policyEnvs{prod, stage}, adminClients{prod.ID: pc, stage.ID: sc})
			r.Refresh(context.Background())
			requests, tokens := scrapeTwice(t, r, []string{url}, func(round int) { counter.Store(int64(10 + 7*round)) })
			if ids(requests) != "stage-id=7" || ids(tokens) != "stage-id=7" {
				t.Fatalf("prod source, no local mapping: requests %s, tokens %s, want stage-id=7 in both", ids(requests), ids(tokens))
			}
		})
	}
}

// In fuseone-gw the label is the route ID. Both environments can use
// the same ID. The source still tells us which name to display.
func TestReviewGatewayReverseLookupUsesSource(t *testing.T) {
	std, ai := reviewGatewayScrapers(t)
	for _, row := range std.buildRows() {
		want := map[int]string{7: "orders-prod", 3: "billing-stage"}[row.RequestsTotal]
		if row.RouteName != want {
			t.Errorf("%d requests: got %q, want %q", row.RequestsTotal, row.RouteName, want)
		}
	}
	for _, row := range ai.buildRows() {
		want := map[int]string{7: "orders-prod", 3: "billing-stage"}[row.PromptTokens]
		if row.RouteName != want {
			t.Errorf("%d tokens: got %q, want %q", row.PromptTokens, row.RouteName, want)
		}
	}
	if got := std.routeResolver.ReverseLookup("42"); got != "42" {
		t.Errorf("ambiguous ID without environment: got %q, want 42", got)
	}
}

func reviewGatewayScrapers(t *testing.T) (*MetricsScraper, *AIMetricsScraper) {
	t.Helper()
	prod, _, pc := newRoutesEnv(t, "prod", map[string]string{"orders-prod": "42"}, true)
	stage, _, sc := newRoutesEnv(t, "stage", map[string]string{"billing-stage": "42"}, false)
	prod.Engine, stage.Engine = EngineFuseoneGW, EngineFuseoneGW
	prod.MetricsURL, stage.MetricsURL = "http://prod.test/metrics", "http://stage.test/metrics"
	r := NewRouteNameResolver(nil, zap.NewNop())
	r.SetEnvironments(policyEnvs{prod, stage}, adminClients{prod.ID: pc, stage.ID: sc})
	r.Refresh(context.Background())
	std := NewMetricsScraper(&config.MetricsConfig{}, nil, nil, zap.NewNop())
	std.UseResolver(r)
	ai := NewAIMetricsScraper(&config.MetricsConfig{}, nil, nil, r, zap.NewNop())
	makeSource := func(url string, count int) scraped {
		t.Helper()
		body := fmt.Sprintf(`# TYPE fuseone_gw_http_status_total counter
fuseone_gw_http_status_total{route="42",code="200"} %[1]d
# TYPE fuseone_gw_llm_prompt_tokens_total counter
fuseone_gw_llm_prompt_tokens_total{route="42",provider="demo",model="test"} %[1]d
`, count)
		families, err := parseFamilies(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return scraped{url: url, families: families}
	}
	for round := range 2 {
		src := []scraped{makeSource(prod.MetricsURL, 10+7*round), makeSource(stage.MetricsURL, 10+3*round)}
		std.processSources(src)
		ai.processSources(src)
	}
	if len(std.buildRows()) != 2 || len(ai.buildRows()) != 2 {
		t.Fatal("expected two source rows per scraper")
	}
	return std, ai
}

func TestReviewRepeatedURLWithinOneEnvironment(t *testing.T) {
	prod, _, pc := newRoutesEnv(t, "prod", map[string]string{"orders": "p"}, true)
	const url = "http://prod.test/metrics"
	prod.MetricsURL = url + ", " + url
	r := NewRouteNameResolver(nil, zap.NewNop())
	r.SetEnvironments(policyEnvs{prod}, adminClients{prod.ID: pc})
	r.Refresh(context.Background())
	if got := r.SourceEnvironment(url); got != prod.ID {
		t.Fatalf("source listed twice by prod: got %s, want %s", got, prod.ID)
	}
}
