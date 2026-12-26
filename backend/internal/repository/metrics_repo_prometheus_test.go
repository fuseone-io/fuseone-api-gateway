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

// routesOn resolves route IDs and names both ways.
type routesOn struct {
	names map[string]string // id -> name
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

func queriesFor(t *testing.T, filter MetricsFilter) string {
	t.Helper()
	fake := &promFake{}
	repo := NewPrometheusMetricsRepository(NewPrometheusClient(fake.server(t).URL, "", ""),
		routesOn{names: map[string]string{"r1": "Orders v1.2"}})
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

// Every environment is on fuseone-gw: the analytics read its families
// only, never APISIX's.
func TestPrometheusQueriesTheGatewaysFamilies(t *testing.T) {
	gw := queriesFor(t, MetricsFilter{RangeStr: "1h"})
	for _, family := range []string{"fuseone_gw_http_status_total{", "fuseone_gw_bandwidth_bytes_total{",
		"fuseone_gw_http_latency_seconds_bucket{", "fuseone_gw_http_latency_seconds_sum{"} {
		if !strings.Contains(gw, family) {
			t.Errorf("no %s in\n%s", family, gw)
		}
	}
	if strings.Contains(gw, "apisix_") || strings.Contains(gw, `type="apisix"`) {
		t.Errorf("reads APISIX's families:\n%s", gw)
	}
	// the request's latency, in seconds, made milliseconds
	if !strings.Contains(gw, `type="request"`) || !strings.Contains(gw, "* 1000") {
		t.Errorf("latency:\n%s", gw)
	}
}

// The gateway labels routes by ID; consumer filters apply to every query,
// quoted as PromQL strings.
func TestPrometheusFiltersByRouteAndConsumer(t *testing.T) {
	filter := MetricsFilter{RangeStr: "1h", RouteIDs: []string{"r1"}, ConsumerNames: []string{"ann", `b"ob.x`}}
	consumer := `consumer=~"ann|b\"ob\\.x"`
	for _, q := range strings.Split(queriesFor(t, filter), "\n") {
		if !strings.Contains(q, `route=~"r1"`) || !strings.Contains(q, consumer) {
			t.Errorf("query without the filters: %s", q)
		}
	}
}

// Top routes carry the route's ID and name.
func TestPrometheusTopRoutesNameAndIdentifyTheRoute(t *testing.T) {
	fake := &promFake{answer: func(string) string {
		return `[{"metric":{"route":"r1"},"value":[1700000000,"10"]}]`
	}}
	repo := NewPrometheusMetricsRepository(NewPrometheusClient(fake.server(t).URL, "", ""),
		routesOn{names: map[string]string{"r1": "Orders v1.2"}})
	routes, err := repo.TopRoutes(context.Background(), MetricsFilter{RangeStr: "1h"}, 5)
	if err != nil || len(routes) != 1 {
		t.Fatalf("%v %+v", err, routes)
	}
	if routes[0].RouteID != "r1" || routes[0].RouteName != "Orders v1.2" {
		t.Errorf("id %q name %q", routes[0].RouteID, routes[0].RouteName)
	}
}
