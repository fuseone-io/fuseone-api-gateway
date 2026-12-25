// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	dto "github.com/prometheus/client_model/go"
	"go.uber.org/zap"
)

// ensure model import is used
var _ model.MetricsRow

func TestParseFamilies(t *testing.T) {
	input := `# HELP apisix_http_status HTTP status codes per service in APISIX
# TYPE apisix_http_status counter
apisix_http_status{code="200",route="test",matched_uri="/test/*",matched_host="",service="",consumer="",node="172.22.0.1:80"} 5
apisix_http_status{code="404",route="test",matched_uri="/test/*",matched_host="",service="",consumer="",node="172.22.0.1:80"} 2
apisix_http_status{code="200",route="orders",matched_uri="/orders/*",matched_host="",service="",consumer="",node="172.22.0.2:80"} 10
# HELP apisix_bandwidth Total bandwidth in bytes
# TYPE apisix_bandwidth counter
apisix_bandwidth{type="ingress",route="test",service="",consumer="",node="172.22.0.1:80"} 12345
apisix_bandwidth{type="egress",route="test",service="",consumer="",node="172.22.0.1:80"} 67890
`
	families, err := parseFamilies(strings.NewReader(input))
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	if _, ok := families["apisix_http_status"]; !ok {
		t.Fatal("expected apisix_http_status family")
	}
	if len(families["apisix_http_status"].Metric) != 3 {
		t.Errorf("expected 3 metrics in apisix_http_status, got %d", len(families["apisix_http_status"].Metric))
	}

	if _, ok := families["apisix_bandwidth"]; !ok {
		t.Fatal("expected apisix_bandwidth family")
	}
	if len(families["apisix_bandwidth"].Metric) != 2 {
		t.Errorf("expected 2 metrics in apisix_bandwidth, got %d", len(families["apisix_bandwidth"].Metric))
	}
}

func TestParseFamilies_EmptyInput(t *testing.T) {
	families, err := parseFamilies(strings.NewReader(""))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(families) != 0 {
		t.Errorf("expected 0 families, got %d", len(families))
	}
}

func TestComputePercentile_Basic(t *testing.T) {
	// Histogram buckets: cumulative counts at each boundary
	// 2 requests <= 5ms, 3 requests <= 10ms, 5 requests <= 50ms, 5 total
	buckets := map[float64]int{
		1:           0,
		5:           2,
		10:          3,
		25:          4,
		50:          5,
		100:         5,
		200:         5,
		500:         5,
		1000:        5,
		math.Inf(1): 5,
	}

	p50 := computePercentile(buckets, 0.50)
	// p50: rank = 0.50 * 5 = 2.5, falls in bucket (5, 10] since count at 5 is 2, count at 10 is 3
	// interpolation: 5 + (10-5) * (2.5-2)/(3-2) = 5 + 5*0.5 = 7.5
	if math.Abs(p50-7.5) > 0.01 {
		t.Errorf("expected p50 ≈ 7.5, got %f", p50)
	}

	p95 := computePercentile(buckets, 0.95)
	// rank = 4.75, falls in bucket (25, 50] since count at 25 is 4, count at 50 is 5
	// interpolation: 25 + (50-25) * (4.75-4)/(5-4) = 25 + 25*0.75 = 43.75
	if math.Abs(p95-43.75) > 0.01 {
		t.Errorf("expected p95 ≈ 43.75, got %f", p95)
	}
}

func TestComputePercentile_AllInOneBucket(t *testing.T) {
	buckets := map[float64]int{
		1:           10,
		5:           10,
		10:          10,
		math.Inf(1): 10,
	}

	p50 := computePercentile(buckets, 0.50)
	// All requests in first bucket (<=1ms)
	// rank = 5, count at 1 = 10 (already covers it)
	// interpolation: 0 + (1-0) * (5-0)/10 = 0.5
	if math.Abs(p50-0.5) > 0.01 {
		t.Errorf("expected p50 ≈ 0.5, got %f", p50)
	}
}

func TestComputePercentile_EmptyBuckets(t *testing.T) {
	buckets := map[float64]int{
		1:           0,
		5:           0,
		math.Inf(1): 0,
	}

	p50 := computePercentile(buckets, 0.50)
	if p50 != 0 {
		t.Errorf("expected p50 = 0 for empty buckets, got %f", p50)
	}
}

func TestProcessMetrics_StatusCodes(t *testing.T) {
	input := `# HELP apisix_http_status HTTP status codes
# TYPE apisix_http_status counter
apisix_http_status{code="200",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 100
apisix_http_status{code="201",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 20
apisix_http_status{code="404",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 5
apisix_http_status{code="500",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 3
apisix_http_status{code="301",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 2
`
	families, _ := parseFamilies(strings.NewReader(input))

	s := &MetricsScraper{
		accumulators: make(map[string]*routeAccumulator),
	}

	// First scrape only records the base, no deltas
	s.processMetrics(families)
	if len(s.accumulators) != 0 {
		t.Fatalf("first scrape should not produce accumulators, got %d", len(s.accumulators))
	}

	// Second scrape with increased values -> produces deltas
	input2 := `# HELP apisix_http_status HTTP status codes
# TYPE apisix_http_status counter
apisix_http_status{code="200",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 110
apisix_http_status{code="201",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 25
apisix_http_status{code="404",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 8
apisix_http_status{code="500",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 4
apisix_http_status{code="301",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 3
`
	families2, _ := parseFamilies(strings.NewReader(input2))
	s.processMetrics(families2)

	acc, ok := s.accumulators["api-v1|"]
	if !ok {
		t.Fatal("expected accumulator for api-v1|")
	}

	// Delta: 200: +10, 201: +5, 404: +3, 500: +1, 301: +1
	expected2xx := 15 // 10 + 5
	expected3xx := 1
	expected4xx := 3
	expected5xx := 1

	got2xx := acc.statusCounts[200] + acc.statusCounts[201]
	got3xx := acc.statusCounts[301]
	got4xx := acc.statusCounts[404]
	got5xx := acc.statusCounts[500]

	if got2xx != expected2xx {
		t.Errorf("2xx: expected %d, got %d", expected2xx, got2xx)
	}
	if got3xx != expected3xx {
		t.Errorf("3xx: expected %d, got %d", expected3xx, got3xx)
	}
	if got4xx != expected4xx {
		t.Errorf("4xx: expected %d, got %d", expected4xx, got4xx)
	}
	if got5xx != expected5xx {
		t.Errorf("5xx: expected %d, got %d", expected5xx, got5xx)
	}
}

func TestProcessMetrics_CounterDelta(t *testing.T) {
	s := &MetricsScraper{
		accumulators: make(map[string]*routeAccumulator),
	}

	scrape1 := `# TYPE apisix_http_status counter
apisix_http_status{code="200",route="test",matched_uri="/t/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 50
`
	scrape2 := `# TYPE apisix_http_status counter
apisix_http_status{code="200",route="test",matched_uri="/t/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 75
`

	families1, _ := parseFamilies(strings.NewReader(scrape1))
	s.processMetrics(families1)

	families2, _ := parseFamilies(strings.NewReader(scrape2))
	s.processMetrics(families2)

	acc := s.accumulators["test|"]
	if acc == nil {
		t.Fatal("expected accumulator for test|")
	}
	if acc.statusCounts[200] != 25 {
		t.Errorf("expected delta of 25, got %d", acc.statusCounts[200])
	}
}

func TestProcessMetrics_CounterReset(t *testing.T) {
	s := &MetricsScraper{
		accumulators: make(map[string]*routeAccumulator),
	}

	// First scrape: counter at 100
	scrape1 := `# TYPE apisix_http_status counter
apisix_http_status{code="200",route="test",matched_uri="/t/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 100
`
	families1, _ := parseFamilies(strings.NewReader(scrape1))
	s.processMetrics(families1)

	// Second scrape: counter at 150 (normal)
	scrape2 := `# TYPE apisix_http_status counter
apisix_http_status{code="200",route="test",matched_uri="/t/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 150
`
	families2, _ := parseFamilies(strings.NewReader(scrape2))
	s.processMetrics(families2)

	// Third scrape: counter at 10 (APISIX restart — counter reset)
	scrape3 := `# TYPE apisix_http_status counter
apisix_http_status{code="200",route="test",matched_uri="/t/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 10
`
	families3, _ := parseFamilies(strings.NewReader(scrape3))
	s.processMetrics(families3)

	acc := s.accumulators["test|"]
	if acc == nil {
		t.Fatal("expected accumulator for test|")
	}
	// 50 (from second scrape delta) + 10 (from counter reset: use current value)
	if acc.statusCounts[200] != 60 {
		t.Errorf("expected 60 after counter reset, got %d", acc.statusCounts[200])
	}
}

func TestFlush_ProducesCorrectRows(t *testing.T) {
	s := &MetricsScraper{
		accumulators:  make(map[string]*routeAccumulator),
		routeResolver: NewRouteNameResolver(nil, zap.NewNop()),
	}

	// Simulate two scrapes for a route
	scrape1 := `# TYPE apisix_http_status counter
apisix_http_status{code="200",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 100
# TYPE apisix_bandwidth counter
apisix_bandwidth{type="ingress",route="api-v1",service="",consumer="",node="10.0.0.1:80"} 5000
apisix_bandwidth{type="egress",route="api-v1",service="",consumer="",node="10.0.0.1:80"} 10000
# TYPE apisix_http_latency histogram
apisix_http_latency_bucket{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80",le="1"} 0
apisix_http_latency_bucket{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80",le="5"} 5
apisix_http_latency_bucket{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80",le="10"} 20
apisix_http_latency_bucket{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80",le="25"} 40
apisix_http_latency_bucket{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80",le="50"} 80
apisix_http_latency_bucket{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80",le="100"} 95
apisix_http_latency_bucket{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80",le="+Inf"} 100
apisix_http_latency_sum{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80"} 2500
apisix_http_latency_count{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80"} 100
`
	families1, _ := parseFamilies(strings.NewReader(scrape1))
	s.processMetrics(families1)

	scrape2 := `# TYPE apisix_http_status counter
apisix_http_status{code="200",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 120
# TYPE apisix_bandwidth counter
apisix_bandwidth{type="ingress",route="api-v1",service="",consumer="",node="10.0.0.1:80"} 6000
apisix_bandwidth{type="egress",route="api-v1",service="",consumer="",node="10.0.0.1:80"} 12000
# TYPE apisix_http_latency histogram
apisix_http_latency_bucket{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80",le="1"} 0
apisix_http_latency_bucket{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80",le="5"} 6
apisix_http_latency_bucket{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80",le="10"} 24
apisix_http_latency_bucket{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80",le="25"} 50
apisix_http_latency_bucket{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80",le="50"} 100
apisix_http_latency_bucket{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80",le="100"} 115
apisix_http_latency_bucket{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80",le="+Inf"} 120
apisix_http_latency_sum{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80"} 3000
apisix_http_latency_count{type="apisix",route="api-v1",service_id="",consumer="",node="10.0.0.1:80"} 120
`
	families2, _ := parseFamilies(strings.NewReader(scrape2))
	s.processMetrics(families2)

	rows := s.buildRows()
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}

	row := rows[0]
	if row.RouteID != "api-v1" {
		t.Errorf("expected route_id=api-v1, got %s", row.RouteID)
	}
	// Delta: 200 code: 120-100 = 20 requests
	if row.RequestsTotal != 20 {
		t.Errorf("expected requests_total=20, got %d", row.RequestsTotal)
	}
	if row.Status2xx != 20 {
		t.Errorf("expected status_2xx=20, got %d", row.Status2xx)
	}
	// Bandwidth delta: ingress 1000, egress 2000
	if row.BandwidthIngress != 1000 {
		t.Errorf("expected bandwidth_ingress=1000, got %d", row.BandwidthIngress)
	}
	if row.BandwidthEgress != 2000 {
		t.Errorf("expected bandwidth_egress=2000, got %d", row.BandwidthEgress)
	}
	// Latency: p50 should be reasonable (delta of 20 requests in histogram)
	if row.LatencyP50 <= 0 {
		t.Errorf("expected positive latency_p50, got %f", row.LatencyP50)
	}
}

func TestProcessMetrics_ConsumerLabel(t *testing.T) {
	s := &MetricsScraper{
		accumulators: make(map[string]*routeAccumulator),
	}

	// Scrape 1: two consumers on the same route
	scrape1 := `# TYPE apisix_http_status counter
apisix_http_status{code="200",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="app-mobile",node="10.0.0.1:80"} 50
apisix_http_status{code="200",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="app-web",node="10.0.0.1:80"} 30
apisix_http_status{code="200",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 20
`
	families1, _ := parseFamilies(strings.NewReader(scrape1))
	s.processMetrics(families1)

	// Scrape 2: counters increase
	scrape2 := `# TYPE apisix_http_status counter
apisix_http_status{code="200",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="app-mobile",node="10.0.0.1:80"} 70
apisix_http_status{code="200",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="app-web",node="10.0.0.1:80"} 45
apisix_http_status{code="200",route="api-v1",matched_uri="/v1/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 25
`
	families2, _ := parseFamilies(strings.NewReader(scrape2))
	s.processMetrics(families2)

	// Should have 3 separate accumulators: route|consumer combinations
	if len(s.accumulators) != 3 {
		t.Fatalf("expected 3 accumulators (per route|consumer), got %d", len(s.accumulators))
	}

	mobileAcc := s.accumulators["api-v1|app-mobile"]
	if mobileAcc == nil {
		t.Fatal("expected accumulator for api-v1|app-mobile")
	}
	if mobileAcc.consumerName != "app-mobile" {
		t.Errorf("expected consumerName=app-mobile, got %s", mobileAcc.consumerName)
	}
	if mobileAcc.statusCounts[200] != 20 {
		t.Errorf("expected mobile delta=20, got %d", mobileAcc.statusCounts[200])
	}

	webAcc := s.accumulators["api-v1|app-web"]
	if webAcc == nil {
		t.Fatal("expected accumulator for api-v1|app-web")
	}
	if webAcc.consumerName != "app-web" {
		t.Errorf("expected consumerName=app-web, got %s", webAcc.consumerName)
	}
	if webAcc.statusCounts[200] != 15 {
		t.Errorf("expected web delta=15, got %d", webAcc.statusCounts[200])
	}

	anonAcc := s.accumulators["api-v1|"]
	if anonAcc == nil {
		t.Fatal("expected accumulator for api-v1| (anonymous)")
	}
	if anonAcc.statusCounts[200] != 5 {
		t.Errorf("expected anon delta=5, got %d", anonAcc.statusCounts[200])
	}
}

func TestFlush_ConsumerInRows(t *testing.T) {
	s := &MetricsScraper{
		accumulators:  make(map[string]*routeAccumulator),
		routeResolver: NewRouteNameResolver(nil, zap.NewNop()),
	}

	scrape1 := `# TYPE apisix_http_status counter
apisix_http_status{code="200",route="orders",matched_uri="/orders/*",matched_host="",service="",consumer="app-mobile",node="10.0.0.1:80"} 100
apisix_http_status{code="200",route="orders",matched_uri="/orders/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 50
`
	families1, _ := parseFamilies(strings.NewReader(scrape1))
	s.processMetrics(families1)

	scrape2 := `# TYPE apisix_http_status counter
apisix_http_status{code="200",route="orders",matched_uri="/orders/*",matched_host="",service="",consumer="app-mobile",node="10.0.0.1:80"} 120
apisix_http_status{code="200",route="orders",matched_uri="/orders/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 60
`
	families2, _ := parseFamilies(strings.NewReader(scrape2))
	s.processMetrics(families2)

	rows := s.buildRows()
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows (one per consumer), got %d", len(rows))
	}

	// Find mobile row
	var mobileRow, anonRow *model.MetricsRow
	for i := range rows {
		if rows[i].ConsumerName == "app-mobile" {
			mobileRow = &rows[i]
		} else if rows[i].ConsumerName == "" {
			anonRow = &rows[i]
		}
	}

	if mobileRow == nil {
		t.Fatal("expected row with consumer_name=app-mobile")
	}
	if mobileRow.RequestsTotal != 20 {
		t.Errorf("expected mobile requests=20, got %d", mobileRow.RequestsTotal)
	}

	if anonRow == nil {
		t.Fatal("expected row with consumer_name='' (anonymous)")
	}
	if anonRow.RequestsTotal != 10 {
		t.Errorf("expected anon requests=10, got %d", anonRow.RequestsTotal)
	}
}

func TestProcessMetrics_MultiNode(t *testing.T) {
	s := &MetricsScraper{
		accumulators: make(map[string]*routeAccumulator),
	}

	// Scrape 1: two nodes, each with different counter values
	scrape1 := `# TYPE apisix_http_status counter
apisix_http_status{code="200",route="api",matched_uri="/api/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 50
apisix_http_status{code="200",route="api",matched_uri="/api/*",matched_host="",service="",consumer="",node="10.0.0.2:80"} 30
`
	families1, _ := parseFamilies(strings.NewReader(scrape1))
	s.processMetrics(families1)

	// Scrape 2: node1 got 5 more requests, node2 got 3 more
	scrape2 := `# TYPE apisix_http_status counter
apisix_http_status{code="200",route="api",matched_uri="/api/*",matched_host="",service="",consumer="",node="10.0.0.1:80"} 55
apisix_http_status{code="200",route="api",matched_uri="/api/*",matched_host="",service="",consumer="",node="10.0.0.2:80"} 33
`
	families2, _ := parseFamilies(strings.NewReader(scrape2))
	s.processMetrics(families2)

	acc := s.accumulators["api|"]
	if acc == nil {
		t.Fatal("expected accumulator for api|")
	}
	// Total delta: 5 + 3 = 8
	if acc.statusCounts[200] != 8 {
		t.Errorf("expected 8 requests across both nodes, got %d", acc.statusCounts[200])
	}
}

// fuseone-gw exports its own families, labelled by route ID and in seconds.
func TestProcessMetrics_FuseoneGw(t *testing.T) {
	resolver := NewRouteNameResolver(nil, zap.NewNop())
	resolver.setRoutes(map[string]string{"Orders API - List orders": "00000000000000000020"})
	s := &MetricsScraper{
		accumulators:  make(map[string]*routeAccumulator),
		routeResolver: resolver,
	}
	scrape := func(ok, blocked, le5ms, le10ms, inf int, sum float64) {
		input := fmt.Sprintf(`# TYPE fuseone_gw_requests_total counter
fuseone_gw_requests_total{route="",status="404"} 50
fuseone_gw_requests_total{route="00000000000000000020",status="200"} %d
fuseone_gw_requests_total{route="00000000000000000020",status="403"} %d
# TYPE fuseone_gw_request_duration_seconds histogram
fuseone_gw_request_duration_seconds_bucket{route="",le="0.005"} 50
fuseone_gw_request_duration_seconds_bucket{route="",le="+Inf"} 50
fuseone_gw_request_duration_seconds_sum{route=""} 0.1
fuseone_gw_request_duration_seconds_count{route=""} 50
fuseone_gw_request_duration_seconds_bucket{route="00000000000000000020",le="0.005"} %d
fuseone_gw_request_duration_seconds_bucket{route="00000000000000000020",le="0.01"} %d
fuseone_gw_request_duration_seconds_bucket{route="00000000000000000020",le="+Inf"} %d
fuseone_gw_request_duration_seconds_sum{route="00000000000000000020"} %g
fuseone_gw_request_duration_seconds_count{route="00000000000000000020"} %d
`, ok, blocked, le5ms, le10ms, inf, sum, inf)
		families, err := parseFamilies(strings.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		s.processMetrics(families)
	}
	scrape(100, 10, 100, 110, 110, 0.5)
	scrape(130, 15, 120, 134, 135, 0.6)

	rows := s.buildRows()
	if len(rows) != 1 {
		t.Fatalf("rows: want 1 (requests without a route are left out), got %d: %+v", len(rows), rows)
	}
	r := rows[0]
	if r.RouteID != "00000000000000000020" || r.RouteName != "Orders API - List orders" {
		t.Errorf("route: got id %q name %q", r.RouteID, r.RouteName)
	}
	if r.RequestsTotal != 35 || r.Status2xx != 30 || r.Status4xx != 5 {
		t.Errorf("counts: total %d 2xx %d 4xx %d", r.RequestsTotal, r.Status2xx, r.Status4xx)
	}
	// seconds become milliseconds, as APISIX reports them
	if r.LatencyCount != 25 || math.Abs(r.LatencySum-100) > 1e-6 {
		t.Errorf("latency sum %v count %d, want 100 ms over 25", r.LatencySum, r.LatencyCount)
	}
	if r.LatencyP50 <= 0 || r.LatencyP50 > 5 || r.LatencyP99 <= 5 || r.LatencyP99 > 10 {
		t.Errorf("percentiles in ms: p50 %v p99 %v", r.LatencyP50, r.LatencyP99)
	}
}

// fuseone-gw's APISIX-like families carry the consumer and bandwidth; when
// a data plane exposes them, its older families are not counted again.
func TestProcessMetrics_FuseoneGwHTTPFamilies(t *testing.T) {
	resolver := NewRouteNameResolver(nil, zap.NewNop())
	resolver.setRoutes(map[string]string{"Orders": "r1"})
	s := &MetricsScraper{
		accumulators:  make(map[string]*routeAccumulator),
		routeResolver: resolver,
	}
	scrape := func(alice, bob, in, out int, le10ms, inf int, sum float64) {
		input := fmt.Sprintf(`# TYPE fuseone_gw_requests_total counter
fuseone_gw_requests_total{route="r1",status="200"} %[1]d
# TYPE fuseone_gw_http_status_total counter
fuseone_gw_http_status_total{code="200",route="r1",service="s1",consumer="alice",node="10.0.0.1"} %[1]d
fuseone_gw_http_status_total{code="500",route="r1",service="s1",consumer="bob",node="10.0.0.2"} %[2]d
# TYPE fuseone_gw_bandwidth_bytes_total counter
fuseone_gw_bandwidth_bytes_total{type="ingress",route="r1",service="s1",consumer="alice",node="10.0.0.1"} %[3]d
fuseone_gw_bandwidth_bytes_total{type="egress",route="r1",service="s1",consumer="alice",node="10.0.0.1"} %[4]d
# TYPE fuseone_gw_http_latency_seconds histogram
fuseone_gw_http_latency_seconds_bucket{type="request",route="r1",service="s1",consumer="alice",node="10.0.0.1",le="0.01"} %[5]d
fuseone_gw_http_latency_seconds_bucket{type="request",route="r1",service="s1",consumer="alice",node="10.0.0.1",le="+Inf"} %[6]d
fuseone_gw_http_latency_seconds_sum{type="request",route="r1",service="s1",consumer="alice",node="10.0.0.1"} %[7]g
fuseone_gw_http_latency_seconds_count{type="request",route="r1",service="s1",consumer="alice",node="10.0.0.1"} %[6]d
fuseone_gw_http_latency_seconds_bucket{type="upstream",route="r1",service="s1",consumer="alice",node="10.0.0.1",le="+Inf"} 999
fuseone_gw_http_latency_seconds_sum{type="upstream",route="r1",service="s1",consumer="alice",node="10.0.0.1"} 999
fuseone_gw_http_latency_seconds_count{type="upstream",route="r1",service="s1",consumer="alice",node="10.0.0.1"} 999
`, alice, bob, in, out, le10ms, inf, sum)
		families, err := parseFamilies(strings.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		s.processMetrics(families)
	}
	scrape(10, 1, 1000, 5000, 10, 10, 0.05)
	scrape(30, 3, 3000, 9000, 25, 30, 0.25)

	rows := s.buildRows()
	byConsumer := map[string]model.MetricsRow{}
	for _, r := range rows {
		byConsumer[r.ConsumerName] = r
	}
	if len(rows) != 2 {
		t.Fatalf("rows: want alice and bob, got %+v", rows)
	}
	a, b := byConsumer["alice"], byConsumer["bob"]
	if a.RouteID != "r1" || a.RouteName != "Orders" {
		t.Errorf("route: id %q name %q", a.RouteID, a.RouteName)
	}
	// the older family's 20 requests are not added to the 20 here
	if a.RequestsTotal != 20 || a.Status2xx != 20 || b.RequestsTotal != 2 || b.Status5xx != 2 {
		t.Errorf("counts: alice %+v bob %+v", a, b)
	}
	if a.BandwidthIngress != 2000 || a.BandwidthEgress != 4000 {
		t.Errorf("bandwidth: in %d out %d", a.BandwidthIngress, a.BandwidthEgress)
	}
	// the request latency, in milliseconds; not the upstream's
	if a.LatencyCount != 20 || math.Abs(a.LatencySum-200) > 1e-6 {
		t.Errorf("latency sum %v count %d, want 200 ms over 20", a.LatencySum, a.LatencyCount)
	}
}

// gwScraper is a scraper fed fuseone-gw's exposition for route "r", with
// buckets at 2.5 s and 5 s.
func gwScraper(t *testing.T) (*MetricsScraper, func(le2500, le5000, inf int, sum float64)) {
	t.Helper()
	s := &MetricsScraper{
		accumulators:  make(map[string]*routeAccumulator),
		routeResolver: NewRouteNameResolver(nil, zap.NewNop()),
	}
	return s, func(le2500, le5000, inf int, sum float64) {
		families, err := parseFamilies(strings.NewReader(fmt.Sprintf(`# TYPE fuseone_gw_requests_total counter
fuseone_gw_requests_total{route="r",status="200"} %d
# TYPE fuseone_gw_request_duration_seconds histogram
fuseone_gw_request_duration_seconds_bucket{route="r",le="2.5"} %d
fuseone_gw_request_duration_seconds_bucket{route="r",le="5"} %d
fuseone_gw_request_duration_seconds_bucket{route="r",le="+Inf"} %d
fuseone_gw_request_duration_seconds_sum{route="r"} %g
fuseone_gw_request_duration_seconds_count{route="r"} %d
`, inf, le2500, le5000, inf, sum, inf)))
		if err != nil {
			t.Fatal(err)
		}
		s.processMetrics(families)
	}
}

// A bucket that did not grow still bounds the ones above it: ten answers
// between 2.5 s and 5 s put the median at 3.75 s, not 2.5 s.
func TestGwHistogram_BucketsThatDidNotGrowStillCount(t *testing.T) {
	s, scrape := gwScraper(t)
	scrape(1, 1, 1, 1)
	scrape(1, 11, 11, 41)
	r := s.buildRows()[0]
	if math.Abs(r.LatencyP50-3750) > 1e-6 {
		t.Errorf("p50: want 3750 ms, got %v", r.LatencyP50)
	}
}

// Answers past the last bucket show its bound, not zero.
func TestGwHistogram_PastTheLastBucketShowsItsBound(t *testing.T) {
	s, scrape := gwScraper(t)
	scrape(1, 1, 1, 1)
	scrape(1, 1, 11, 61)
	r := s.buildRows()[0]
	if r.LatencyP50 != 5000 || r.LatencyP99 != 5000 {
		t.Errorf("p50 %v p99 %v, want the last bound, 5000 ms", r.LatencyP50, r.LatencyP99)
	}
}

// A restarted gateway resets the whole histogram: sum and count are taken
// from the new process together.
func TestGwHistogram_ResetTakesSumAndCountTogether(t *testing.T) {
	s, scrape := gwScraper(t)
	scrape(10, 10, 10, 1)
	scrape(2, 2, 2, 2)
	r := s.buildRows()[0]
	if r.LatencyCount != 2 || math.Abs(r.LatencySum-2000) > 1e-6 {
		t.Errorf("after a reset: sum %v count %d, want 2000 ms over 2", r.LatencySum, r.LatencyCount)
	}
}

// Series a scrape no longer shows are forgotten: when they come back (a
// restart), all they count is new.
func TestScraper_ForgetsSeriesThatAreGone(t *testing.T) {
	s, scrape := gwScraper(t)
	scrape(10, 10, 10, 1)
	s.processMetrics(map[string]*dto.MetricFamily{})
	if len(s.counters.prev) != 0 {
		t.Errorf("after an empty scrape: %d series kept", len(s.counters.prev))
	}
	scrape(12, 12, 12, 1.2)
	if r := s.buildRows()[0]; r.RequestsTotal != 12 {
		t.Errorf("requests: want 12, got %d", r.RequestsTotal)
	}
}

// Names are found by ID through an index, not by scanning the routes.
func TestRouteNameResolver_ReverseLookup(t *testing.T) {
	r := NewRouteNameResolver(nil, zap.NewNop())
	r.setRoutes(map[string]string{"Orders": "1", "Payments": "2"})
	if got := r.ReverseLookup("2"); got != "Payments" {
		t.Errorf("2: got %q", got)
	}
	if got := r.ReverseLookup("9"); got != "9" {
		t.Errorf("unknown id: got %q, want it back", got)
	}
	if got := r.Resolve("Orders"); got != "1" {
		t.Errorf("Orders: got %q", got)
	}
}

// The resolver tells the engine of the gateway its routes are of, so the
// Prometheus backend reads that engine's families.
func TestRouteNameResolver_TellsTheGatewayEngine(t *testing.T) {
	var _ repository.GatewayEngineTeller = (*RouteNameResolver)(nil)
	var _ repository.RouteNameResolver = (*RouteNameResolver)(nil)
	ctx := context.Background()
	if got := NewRouteNameResolver(nil, zap.NewNop()).GatewayEngine(ctx); got != EngineAPISIX {
		t.Errorf("no client: %s", got)
	}
	apisix := NewAPISIXClient(&config.APISIXConfig{AdminURL: "http://127.0.0.1:1"}, zap.NewNop())
	if got := NewRouteNameResolver(apisix, zap.NewNop()).GatewayEngine(ctx); got != EngineAPISIX {
		t.Errorf("apisix: %s", got)
	}
	gw := NewStoreAdminClient(nil, uuid.New(), nil, nil)
	if got := NewRouteNameResolver(gw, zap.NewNop()).GatewayEngine(ctx); got != EngineFuseoneGW {
		t.Errorf("gateway: %s", got)
	}
}

// Run keeps the map current on its own (the Prometheus backend has no
// scraper refreshing it): at once, then every interval, until cancelled.
func TestRouteNameResolver_RunRefreshesOnItsOwn(t *testing.T) {
	var name atomic.Value
	name.Store("Orders")
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"total":1,"list":[{"key":"/apisix/routes/r1","value":{"id":"r1","name":%q}}]}`, name.Load())
	}))
	defer admin.Close()
	r := NewRouteNameResolver(NewAPISIXClient(&config.APISIXConfig{AdminURL: admin.URL}, zap.NewNop()), zap.NewNop())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx, 10*time.Millisecond); close(done) }()
	waitFor := func(want string) {
		deadline := time.Now().Add(2 * time.Second)
		for r.ReverseLookup("r1") != want {
			if time.Now().After(deadline) {
				t.Fatalf("r1: %q, want %q", r.ReverseLookup("r1"), want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor("Orders")
	name.Store("Orders v2")
	waitFor("Orders v2")
	cancel()
	<-done
}
