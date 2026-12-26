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

// routeSource serves fuseone-gw's request and token counters of the
// routes given by ID, at whatever count holds.
func routeSource(t *testing.T, routes ...string) (*atomic.Int64, string) {
	t.Helper()
	var count atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := count.Load()
		var status, tokens strings.Builder
		for _, id := range routes {
			fmt.Fprintf(&status, "fuseone_gw_http_status_total{route=%q,code=\"200\"} %d\n", id, n)
			fmt.Fprintf(&tokens, "fuseone_gw_llm_prompt_tokens_total{route=%q,provider=\"demo\",model=\"test\"} %d\n", id, n)
		}
		fmt.Fprintf(w, "# TYPE fuseone_gw_http_status_total counter\n%s# TYPE fuseone_gw_llm_prompt_tokens_total counter\n%s",
			status.String(), tokens.String())
	}))
	t.Cleanup(srv.Close)
	return &count, srv.URL
}

// scrapeTwice scrapes urls with both scrapers, setting each source's count
// before every round; it returns route name → requests and route name →
// tokens (the ID where the route has no name).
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
		requests[row.RouteName] += row.RequestsTotal
	}
	for _, row := range ai.buildRows() {
		tokens[row.RouteName] += row.PromptTokens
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

// Two environments' data planes scraped together, each serving the route
// deployed to both with one ID: each one's traffic goes to its own
// environment's route, under the name it has there.
func TestScrapersKeepEachSourcesEnvironment(t *testing.T) {
	prodCount, prodURL := routeSource(t, "orders-id")
	stageCount, stageURL := routeSource(t, "orders-id")
	prod, _, pc := newRoutesEnv(t, "prod", map[string]string{"orders": "orders-id"}, true)
	stage, _, sc := newRoutesEnv(t, "stage", map[string]string{"orders-stage": "orders-id"}, false)
	prod.MetricsURL, stage.MetricsURL = prodURL, stageURL
	r := NewRouteNameResolver(nil, zap.NewNop())
	r.SetEnvironments(policyEnvs{prod, stage}, adminClients{prod.ID: pc, stage.ID: sc})
	r.Refresh(context.Background())

	requests, tokens := scrapeTwice(t, r, []string{prodURL, stageURL}, func(round int) {
		prodCount.Store(int64(10 + 7*round))
		stageCount.Store(int64(20 + 3*round))
	})
	want := "orders-stage=3 orders=7"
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
	aCount, aURL := routeSource(t, "orders-id")
	bCount, bURL := routeSource(t, "orders-id")
	prod, _, pc := newRoutesEnv(t, "prod", map[string]string{"orders": "orders-id"}, true)
	stage, _, sc := newRoutesEnv(t, "stage", map[string]string{"orders-stage": "orders-id"}, false)
	prod.MetricsURL = aURL + ", " + bURL
	r := NewRouteNameResolver(nil, zap.NewNop())
	r.SetEnvironments(policyEnvs{prod, stage}, adminClients{prod.ID: pc, stage.ID: sc})
	r.Refresh(context.Background())

	requests, tokens := scrapeTwice(t, r, []string{aURL, bURL}, func(round int) {
		aCount.Store(int64(10 + 2*round))
		bCount.Store(int64(10 + 5*round))
	})
	want := "orders=7"
	if got := ids(requests); got != want {
		t.Errorf("requests %s, want %s", got, want)
	}
	if got := ids(tokens); got != want {
		t.Errorf("tokens %s, want %s", got, want)
	}
}

// A source no environment lists (or that two list) cannot tell which
// environment it serves: an ID the environments name differently stays
// unnamed rather than named after whichever environment was listed last.
// An ID only one environment has is still named.
func TestScrapersLeaveAnAmbiguousIDOfAnUnknownSource(t *testing.T) {
	count, url := routeSource(t, "orders-id", "billing-id")
	other, otherURL := routeSource(t, "orders-id")
	prod, _, pc := newRoutesEnv(t, "prod", map[string]string{"orders": "orders-id", "billing": "billing-id"}, true)
	stage, _, sc := newRoutesEnv(t, "stage", map[string]string{"orders-stage": "orders-id"}, false)
	prod.MetricsURL, stage.MetricsURL = otherURL, otherURL // listed twice
	for _, envs := range [][]model.Environment{{prod, stage}, {stage, prod}} {
		r := NewRouteNameResolver(nil, zap.NewNop())
		r.SetEnvironments(policyEnvs(envs), adminClients{prod.ID: pc, stage.ID: sc})
		r.Refresh(context.Background())
		if got := r.ReverseLookup("orders-id"); got != "orders-id" {
			t.Errorf("ReverseLookup(orders-id) = %s, want it unnamed", got)
		}
		if got := r.ReverseLookup("billing-id"); got != "billing" {
			t.Errorf("ReverseLookup(billing-id) = %s, want billing", got)
		}
		requests, tokens := scrapeTwice(t, r, []string{url, otherURL}, func(round int) {
			count.Store(int64(10 + 4*round))
			other.Store(int64(10 + round))
		})
		want := "billing=4 orders-id=5"
		if got := ids(requests); got != want {
			t.Errorf("requests %s, want %s", got, want)
		}
		if got := ids(tokens); got != want {
			t.Errorf("tokens %s, want %s", got, want)
		}
	}
}
