// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"go.uber.org/zap"
)

// gwRequests is what one fuseone-gw replica shows: n requests, 200, route 42.
func gwRequests(t *testing.T, n int) map[string]*dto.MetricFamily {
	t.Helper()
	f, err := parseFamilies(strings.NewReader(fmt.Sprintf(
		"# TYPE fuseone_gw_requests_total counter\nfuseone_gw_requests_total{route=\"42\",status=\"200\"} %d\n", n)))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func requestsCounted(s *MetricsScraper) int {
	total := 0
	for _, row := range s.buildRows() {
		total += row.RequestsTotal
	}
	return total
}

func newSourcesScraper() *MetricsScraper {
	s := NewMetricsScraper(nil, nil, nil, zap.NewNop())
	s.routeResolver.setRoutes(map[string]string{"Orders": "42"})
	return s
}

var errDown = errors.New("down")

// Each replica is its own counter: its delta is taken from its own last
// value, then the replicas are added.
func TestSources_ReplicasCountEachFromItsOwnBase(t *testing.T) {
	s := newSourcesScraper()
	s.processSources([]scraped{{"a", gwRequests(t, 100), nil}, {"b", gwRequests(t, 10), nil}})
	s.processSources([]scraped{{"a", gwRequests(t, 101), nil}, {"b", gwRequests(t, 11), nil}})
	if got := requestsCounted(s); got != 2 {
		t.Errorf("two replicas, one request each: counted %d", got)
	}
}

// One replica restarting counts what it served since, not the other's.
func TestSources_OneReplicaRestarts(t *testing.T) {
	s := newSourcesScraper()
	s.processSources([]scraped{{"a", gwRequests(t, 100), nil}, {"b", gwRequests(t, 50), nil}})
	s.processSources([]scraped{{"a", gwRequests(t, 101), nil}, {"b", gwRequests(t, 3), nil}})
	if got := requestsCounted(s); got != 4 {
		t.Errorf("1 on a, 3 on a restarted b: counted %d", got)
	}
}

// A replica that cannot be read keeps its base: when it is back, what it
// served meanwhile is counted once; the others are counted all along.
func TestSources_AReplicaAwayKeepsItsBase(t *testing.T) {
	s := newSourcesScraper()
	s.processSources([]scraped{{"a", gwRequests(t, 100), nil}, {"b", gwRequests(t, 10), nil}})
	s.processSources([]scraped{{"a", gwRequests(t, 101), nil}, {"b", nil, errDown}})
	if got := requestsCounted(s); got != 1 {
		t.Errorf("while b is away: counted %d", got)
	}
	s.processSources([]scraped{{"a", gwRequests(t, 102), nil}, {"b", gwRequests(t, 12), nil}})
	if got := requestsCounted(s); got != 4 {
		t.Errorf("b back with 2 more: counted %d", got)
	}
}

// A replica read for the first time is a base, as every source is on the
// first scrape: its whole past is not counted as one minute.
func TestSources_AReplicaFirstReadLaterIsABase(t *testing.T) {
	s := newSourcesScraper()
	s.processSources([]scraped{{"a", gwRequests(t, 100), nil}, {"b", nil, errDown}})
	s.processSources([]scraped{{"a", gwRequests(t, 101), nil}, {"b", gwRequests(t, 500), nil}})
	if got := requestsCounted(s); got != 1 {
		t.Errorf("b first read at 500: counted %d", got)
	}
}

// Every source is read; one down is reported, the others still are.
func TestScrapeSources_ReadsEachOnItsOwn(t *testing.T) {
	serve := func(status int, body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
	}
	gw := serve(200, "# TYPE fuseone_gw_requests_total counter\nfuseone_gw_requests_total{route=\"r\",status=\"200\"} 2\n")
	defer gw.Close()
	down := serve(503, "")
	defer down.Close()

	got := scrapeSources(context.Background(), http.DefaultClient, gw.URL+", "+down.URL)
	if len(got) != 2 {
		t.Fatalf("sources: %+v", got)
	}
	if got[0].url != gw.URL || got[0].err != nil || got[0].families["fuseone_gw_requests_total"] == nil {
		t.Errorf("first: %+v", got[0])
	}
	if got[1].url != down.URL || got[1].err == nil {
		t.Errorf("second: want an error, got %+v", got[1])
	}
}

// Token counters too: per replica.
func TestSources_TokensPerReplica(t *testing.T) {
	resolver := NewRouteNameResolver(nil, zap.NewNop())
	s := NewAIMetricsScraper(nil, nil, nil, resolver, zap.NewNop())
	tokens := func(n int) map[string]*dto.MetricFamily {
		f, err := parseFamilies(strings.NewReader(fmt.Sprintf(
			"# TYPE fuseone_gw_llm_prompt_tokens_total counter\n"+
				"fuseone_gw_llm_prompt_tokens_total{route=\"30\",node=\"n\",provider=\"p\",model=\"m\"} %d\n", n)))
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	s.processSources([]scraped{{"a", tokens(100), nil}, {"b", tokens(10), nil}})
	s.processSources([]scraped{{"a", tokens(105), nil}, {"b", tokens(17), nil}})
	total := 0
	for _, r := range s.buildRows() {
		total += r.PromptTokens
	}
	if total != 12 {
		t.Errorf("5 and 7 tokens: counted %d", total)
	}
}
