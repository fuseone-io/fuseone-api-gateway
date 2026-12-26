// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
)

// The route name is not a unique key. Losing one ID here can also
// make an ambiguous ID appear to have a unique name in another environment.
func TestReviewRouteIDsSurviveSharedNames(t *testing.T) {
	ctx := context.Background()
	prod := model.Environment{ID: uuid.New(), Slug: "prod", IsDefault: true}
	stage := model.Environment{ID: uuid.New(), Slug: "stage"}
	store := newMemStore(prod.ID, stage.ID)
	log := zap.NewNop()
	clients := adminClients{prod.ID: NewStoreAdminClient(store, prod.ID, nil, log), stage.ID: NewStoreAdminClient(store, stage.ID, nil, log)}
	for _, row := range []struct {
		env      uuid.UUID
		id, name string
	}{
		{prod.ID, "10", "Orders"}, {prod.ID, "20", "Orders"}, {stage.ID, "10", "Billing"},
	} {
		value := fmt.Sprintf(`{"name":%q,"uri":"/%s"}`, row.name, row.id)
		if _, err := clients[row.env].CreateWithID(ctx, "routes", row.id, []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	r := NewRouteNameResolver(clients[prod.ID], log)
	r.Refresh(ctx)
	for _, id := range []string{"10", "20"} {
		if name := r.ReverseLookup(id); name != "Orders" {
			t.Errorf("single environment: %s => %s", id, name)
		}
	}
	r.SetEnvironments(policyEnvs{prod, stage}, clients)
	r.Refresh(ctx)
	for _, id := range []string{"10", "20"} {
		if name := r.ReverseLookupIn(prod.ID, id); name != "Orders" {
			t.Errorf("prod: %s => %s", id, name)
		}
	}
	if name := r.ReverseLookup("10"); name != "10" {
		t.Errorf("ambiguous ID 10 resolved to %q", name)
	}
}

// Both scrapers read the same data plane. A successful HTTP response
// containing only the retired gateway's metrics is not a valid sample.
func TestReviewLegacyEndpointCannotResetDeltas(t *testing.T) {
	for _, tc := range []struct {
		name   string
		counts []int64
		want   int
	}{
		{"between_reads", []int64{100, -1, 107}, 7},
		{"before_first_read", []int64{-1, 100, 107}, 7},
		{"mixed", []int64{100, 107}, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var n atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				fmt.Fprintln(w, "# TYPE apisix_etcd_reachable gauge\napisix_etcd_reachable 1")
				if v := n.Load(); v >= 0 {
					fmt.Fprintf(w, `# TYPE fuseone_gw_http_status_total counter
fuseone_gw_http_status_total{route="42",code="200"} %[1]d
# TYPE fuseone_gw_llm_prompt_tokens_total counter
fuseone_gw_llm_prompt_tokens_total{route="42",provider="demo",model="test"} %[1]d
`, v)
				}
			}))
			defer srv.Close()
			cfg := &config.MetricsConfig{ScrapeURL: srv.URL + "/metrics"}
			s := NewMetricsScraper(cfg, nil, nil, zap.NewNop())
			ai := NewAIMetricsScraper(cfg, nil, nil, s.routeResolver, zap.NewNop())
			for _, v := range tc.counts {
				n.Store(v)
				for _, read := range []func(context.Context) error{s.scrapeOnce, ai.scrapeOnce} {
					if err := read(context.Background()); (err != nil) != (v < 0) {
						t.Errorf("counter %d: unexpected scrape result %v", v, err)
					}
				}
			}
			if got := requestsCounted(s); got != tc.want {
				t.Errorf("HTTP requests: got %d, want %d", got, tc.want)
			}
			var total int
			for _, row := range ai.buildRows() {
				total += row.PromptTokens
			}
			if total != tc.want {
				t.Errorf("AI tokens: got %d, want %d", total, tc.want)
			}
		})
	}
}

// Health and both scrapers must agree on what a pathless metrics URL names.
// The default environment includes unassigned samples, so an attribution
// miss would put the staging traffic in the default view.
func TestReviewSourcePathAndEnvironment(t *testing.T) {
	ctx := context.Background()
	var count atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/metrics" || req.URL.RawQuery != "dp=a" {
			http.NotFound(w, req)
			return
		}
		fmt.Fprintf(w, `# TYPE fuseone_gw_http_status_total counter
fuseone_gw_http_status_total{route="42",code="200"} %[1]d
# TYPE fuseone_gw_llm_prompt_tokens_total counter
fuseone_gw_llm_prompt_tokens_total{route="42",provider="demo",model="test"} %[1]d
`, count.Load())
	}))
	defer srv.Close()
	base := srv.URL
	prod, _, pc := newRoutesEnv(t, "prod", map[string]string{"prod-orders": "42"}, true)
	stage, _, sc := newRoutesEnv(t, "stage", map[string]string{"stage-orders": "42"}, false)
	stage.MetricsURL = base + "/?dp=a"
	r := NewRouteNameResolver(nil, zap.NewNop())
	r.SetEnvironments(policyEnvs{prod, stage}, adminClients{prod.ID: pc, stage.ID: sc})
	r.Refresh(ctx)
	explicit := base + "/metrics?dp=a"
	if got := r.SourceEnvironment(explicit); got != stage.ID {
		t.Errorf("staging endpoint has owner %s, want %s", got, stage.ID)
	}
	if got := r.SourceEnvironment(base + "/metrics?dp=b"); got != uuid.Nil {
		t.Error("distinct query merged")
	}
	for _, tc := range []struct{ name, urls string }{
		{"explicit", explicit},
		{"implicit", stage.MetricsURL},
		{"same_source_twice", stage.MetricsURL + "," + explicit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.MetricsConfig{ScrapeURL: tc.urls}
			std := NewMetricsScraper(cfg, nil, nil, zap.NewNop())
			std.UseResolver(r)
			ai := NewAIMetricsScraper(cfg, nil, nil, r, zap.NewNop())
			for _, n := range []int64{10, 17} {
				count.Store(n)
				if err := std.scrapeOnce(ctx); err != nil {
					t.Fatal(err)
				}
				if err := ai.scrapeOnce(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if rows := std.buildRows(); len(rows) != 1 || rows[0].RequestsTotal != 7 || rows[0].EnvironmentID != stage.ID || rows[0].RouteName != "stage-orders" {
				t.Errorf("HTTP staging row: %+v", rows)
			}
			if rows := ai.buildRows(); len(rows) != 1 || rows[0].PromptTokens != 7 || rows[0].EnvironmentID != stage.ID || rows[0].RouteName != "stage-orders" {
				t.Errorf("AI staging row: %+v", rows)
			}
		})
	}
	prod.MetricsURL = explicit
	r.SetEnvironments(policyEnvs{prod, stage}, adminClients{prod.ID: pc, stage.ID: sc})
	r.Refresh(ctx)
	if got := r.SourceEnvironment(explicit); got != uuid.Nil {
		t.Errorf("shared endpoint assigned to %s", got)
	}
}
