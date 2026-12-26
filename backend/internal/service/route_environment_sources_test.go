// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
)

// routeSource serves the APISIX-like request and token counters of the
// route named "orders", at whatever count holds.
func routeSource(t *testing.T) (*atomic.Int64, string) {
	t.Helper()
	var count atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := count.Load()
		fmt.Fprintf(w, `# TYPE apisix_http_status counter
apisix_http_status{route="orders",code="200"} %d
# TYPE apisix_ai_llm_prompt_tokens_total counter
apisix_ai_llm_prompt_tokens_total{route="orders",ai_provider="demo",ai_model="test"} %d
`, n, n)
	}))
	t.Cleanup(srv.Close)
	return &count, srv.URL
}

// scrapeTwice scrapes urls with both scrapers, setting each source's count
// before every round; it returns route ID → requests and route ID → tokens.
func scrapeTwice(t *testing.T, r *RouteNameResolver, urls []string, rounds func(round int)) (map[string]int, map[string]int) {
	t.Helper()
	ctx := context.Background()
	cfg := &config.MetricsConfig{ScrapeURL: strings.Join(urls, ",")}
	std := NewMetricsScraper(cfg, nil, nil, zap.NewNop())
	std.UseResolver(r)
	ai := NewAIMetricsScraper(cfg, nil, nil, r, zap.NewNop())
	for round := range 2 {
		rounds(round)
		if err := std.scrapeOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if err := ai.scrapeOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	requests, tokens := map[string]int{}, map[string]int{}
	for _, row := range std.buildRows() {
		requests[row.RouteID] += row.RequestsTotal
	}
	for _, row := range ai.buildRows() {
		tokens[row.RouteID] += row.PromptTokens
	}
	return requests, tokens
}

func ids(m map[string]int) string {
	var out []string
	for id, n := range m {
		out = append(out, fmt.Sprintf("%s=%d", id, n))
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

// Two environments' gateways scraped together, each serving a route named
// orders: each one's traffic goes to its own environment's route.
func TestScrapersKeepEachSourcesEnvironment(t *testing.T) {
	prodCount, prodURL := routeSource(t)
	stageCount, stageURL := routeSource(t)
	prod, _, pc := newRoutesEnv(t, "prod", map[string]string{"orders": "prod-id"}, true)
	stage, _, sc := newRoutesEnv(t, "stage", map[string]string{"orders": "stage-id"}, false)
	prod.MetricsURL, stage.MetricsURL = prodURL, stageURL
	r := NewRouteNameResolver(nil, zap.NewNop())
	r.SetEnvironments(policyEnvs{prod, stage}, adminClients{prod.ID: pc, stage.ID: sc})
	r.Refresh(context.Background())

	requests, tokens := scrapeTwice(t, r, []string{prodURL, stageURL}, func(round int) {
		prodCount.Store(int64(10 + 7*round))
		stageCount.Store(int64(20 + 3*round))
	})
	want := "prod-id=7 stage-id=3"
	if got := ids(requests); got != want {
		t.Errorf("requests %s, want %s", got, want)
	}
	if got := ids(tokens); got != want {
		t.Errorf("tokens %s, want %s", got, want)
	}
}

// Two data planes of one environment (its metrics URL lists both): their
// traffic adds up on that environment's route.
func TestScrapersAddTheDataPlanesOfAnEnvironment(t *testing.T) {
	aCount, aURL := routeSource(t)
	bCount, bURL := routeSource(t)
	prod, _, pc := newRoutesEnv(t, "prod", map[string]string{"orders": "prod-id"}, true)
	stage, _, sc := newRoutesEnv(t, "stage", map[string]string{"orders": "stage-id"}, false)
	prod.MetricsURL = aURL + ", " + bURL
	r := NewRouteNameResolver(nil, zap.NewNop())
	r.SetEnvironments(policyEnvs{prod, stage}, adminClients{prod.ID: pc, stage.ID: sc})
	r.Refresh(context.Background())

	requests, tokens := scrapeTwice(t, r, []string{aURL, bURL}, func(round int) {
		aCount.Store(int64(10 + 2*round))
		bCount.Store(int64(10 + 5*round))
	})
	want := "prod-id=7"
	if got := ids(requests); got != want {
		t.Errorf("requests %s, want %s", got, want)
	}
	if got := ids(tokens); got != want {
		t.Errorf("tokens %s, want %s", got, want)
	}
}

// A source no environment lists (or that two list) cannot tell which
// orders it counts: its name stays unresolved rather than taken from
// whichever environment was listed last. A name only one environment has
// still resolves.
func TestScrapersLeaveAnAmbiguousNameOfAnUnknownSource(t *testing.T) {
	count, url := routeSource(t)
	other, otherURL := routeSource(t)
	prod, _, pc := newRoutesEnv(t, "prod", map[string]string{"orders": "prod-id", "billing": "billing-id"}, true)
	stage, _, sc := newRoutesEnv(t, "stage", map[string]string{"orders": "stage-id"}, false)
	prod.MetricsURL, stage.MetricsURL = otherURL, otherURL // listed twice
	for _, envs := range [][]model.Environment{{prod, stage}, {stage, prod}} {
		r := NewRouteNameResolver(nil, zap.NewNop())
		r.SetEnvironments(policyEnvs(envs), adminClients{prod.ID: pc, stage.ID: sc})
		r.Refresh(context.Background())
		if got := r.Resolve("orders"); got != "orders" {
			t.Errorf("Resolve(orders) = %s, want it unresolved", got)
		}
		if got := r.Resolve("billing"); got != "billing-id" {
			t.Errorf("Resolve(billing) = %s, want billing-id", got)
		}
		requests, tokens := scrapeTwice(t, r, []string{url, otherURL}, func(round int) {
			count.Store(int64(10 + 4*round))
			other.Store(int64(10 + round))
		})
		want := "orders=5"
		if got := ids(requests); got != want {
			t.Errorf("requests %s, want %s", got, want)
		}
		if got := ids(tokens); got != want {
			t.Errorf("tokens %s, want %s", got, want)
		}
	}
}
