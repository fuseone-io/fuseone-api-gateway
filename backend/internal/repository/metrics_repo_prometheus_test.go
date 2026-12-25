// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// promFake answers every query with `result` (a vector or matrix of one
// sample per series, labelled by `label`) and keeps the queries it got.
type promFake struct {
	mu      sync.Mutex
	queries []string
	answer  func(query string) string
}

func (p *promFake) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		p.mu.Lock()
		p.queries = append(p.queries, q)
		p.mu.Unlock()
		result := `[]`
		if p.answer != nil {
			result = p.answer(q)
		}
		kind := "vector"
		if strings.HasSuffix(r.URL.Path, "query_range") {
			kind = "matrix"
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"` + kind + `","result":` + result + `}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (p *promFake) all() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.queries, "\n")
}

// routesOn resolves route IDs and names both ways and tells the engine.
type routesOn struct {
	engine string
	names  map[string]string // id -> name
}

func (r routesOn) ReverseLookup(id string) string {
	if n, ok := r.names[id]; ok {
		return n
	}
	return id
}

func (r routesOn) Resolve(name string) string {
	for id, n := range r.names {
		if n == name {
			return id
		}
	}
	return name
}

func (r routesOn) GatewayEngine(context.Context) string { return r.engine }

func queriesFor(t *testing.T, engine string, filter MetricsFilter) string {
	t.Helper()
	fake := &promFake{}
	repo := NewPrometheusMetricsRepository(NewPrometheusClient(fake.server(t).URL, "", ""),
		routesOn{engine: engine, names: map[string]string{"r1": "Orders v1.2"}})
	ctx := context.Background()
	if _, err := repo.TimeSeries(ctx, filter); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Summary(ctx, filter); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.TopRoutes(ctx, filter, 5); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.TopConsumers(ctx, filter, 5); err != nil {
		t.Fatal(err)
	}
	return fake.all()
}

// An environment on the FuseOne Gateway is read from its families only, and
// one on APISIX from APISIX's: a Prometheus scraping both during a
// migration does not count a request twice.
func TestPrometheusQueriesTheFamiliesOfTheEnvironmentsEngine(t *testing.T) {
	gw := queriesFor(t, "fuseone-gw", MetricsFilter{RangeStr: "1h"})
	for _, family := range []string{"fuseone_gw_http_status_total{", "fuseone_gw_bandwidth_bytes_total{",
		"fuseone_gw_http_latency_seconds_bucket{", "fuseone_gw_http_latency_seconds_sum{"} {
		if !strings.Contains(gw, family) {
			t.Errorf("gw: no %s in\n%s", family, gw)
		}
	}
	if strings.Contains(gw, "apisix_") || strings.Contains(gw, `type="apisix"`) {
		t.Errorf("gw reads APISIX's families:\n%s", gw)
	}
	// the request's latency, in seconds, made milliseconds
	if !strings.Contains(gw, `type="request"`) || !strings.Contains(gw, "* 1000") {
		t.Errorf("gw latency:\n%s", gw)
	}

	apisix := queriesFor(t, "apisix", MetricsFilter{RangeStr: "1h"})
	if strings.Contains(apisix, "fuseone_gw_") || !strings.Contains(apisix, "apisix_http_status{") {
		t.Errorf("apisix:\n%s", apisix)
	}
	if strings.Contains(apisix, "* 1000") {
		t.Errorf("apisix latency is in milliseconds already:\n%s", apisix)
	}
}

// The gateway labels routes by ID, APISIX by name; consumer filters apply
// to every query, quoted as PromQL strings.
func TestPrometheusFiltersByRouteAndConsumer(t *testing.T) {
	filter := MetricsFilter{RangeStr: "1h", RouteIDs: []string{"r1"}, ConsumerNames: []string{"ann", `b"ob.x`}}
	consumer := `consumer=~"ann|b\"ob\\.x"`

	gw := queriesFor(t, "fuseone-gw", filter)
	for _, q := range strings.Split(gw, "\n") {
		if !strings.Contains(q, `route=~"r1"`) || !strings.Contains(q, consumer) {
			t.Errorf("gw query without the filters: %s", q)
		}
	}

	apisix := queriesFor(t, "apisix", filter)
	for _, q := range strings.Split(apisix, "\n") {
		if !strings.Contains(q, `route=~"Orders v1\\.2"`) || !strings.Contains(q, consumer) {
			t.Errorf("apisix query without the filters: %s", q)
		}
	}
}

// Top routes carry the route's ID and name on either engine.
func TestPrometheusTopRoutesNameAndIdentifyTheRoute(t *testing.T) {
	for engine, label := range map[string]string{"fuseone-gw": "r1", "apisix": "Orders v1.2"} {
		fake := &promFake{answer: func(string) string {
			return `[{"metric":{"route":"` + label + `"},"value":[1700000000,"10"]}]`
		}}
		repo := NewPrometheusMetricsRepository(NewPrometheusClient(fake.server(t).URL, "", ""),
			routesOn{engine: engine, names: map[string]string{"r1": "Orders v1.2"}})
		routes, err := repo.TopRoutes(context.Background(), MetricsFilter{RangeStr: "1h"}, 5)
		if err != nil || len(routes) != 1 {
			t.Fatalf("%s: %v %+v", engine, err, routes)
		}
		if routes[0].RouteID != "r1" || routes[0].RouteName != "Orders v1.2" {
			t.Errorf("%s: id %q name %q", engine, routes[0].RouteID, routes[0].RouteName)
		}
	}
}
