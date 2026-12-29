// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// scrape serves the exposition and parses it with Prometheus's own parser.
func scrape(t *testing.T, h http.Handler) map[string]*dto.MetricFamily {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("content type %q", ct)
	}
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(rec.Body.String()))
	if err != nil {
		t.Fatalf("parse exposition: %v\n%s", err, rec.Body.String())
	}
	return families
}

// sample finds the metric of a family whose labels include want.
func sample(t *testing.T, fams map[string]*dto.MetricFamily, name string, want map[string]string) *dto.Metric {
	t.Helper()
	f, ok := fams[name]
	if !ok {
		t.Fatalf("family %s missing", name)
	}
	for _, m := range f.GetMetric() {
		labels := map[string]string{}
		for _, l := range m.GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		match := true
		for k, v := range want {
			if labels[k] != v {
				match = false
			}
		}
		if match {
			return m
		}
	}
	t.Fatalf("%s has no sample with %v", name, want)
	return nil
}

func value(m *dto.Metric) float64 {
	switch {
	case m.Counter != nil:
		return m.Counter.GetValue()
	case m.Gauge != nil:
		return m.Gauge.GetValue()
	}
	return math.NaN()
}

func TestExpositionFamilies(t *testing.T) {
	c := NewCollector()
	id := uuid.MustParse("6f1c1d7e-8a4b-4c58-9a51-0f2a3b4c5d6e")
	ctr := c.For(id)
	ctr.ProduceTotal.Add(3)
	ctr.ProduceErrors.Add(1)
	ctr.ProduceLatency.Observe(3 * time.Millisecond)
	ctr.ProduceLatency.Observe(2 * time.Second)
	ctr.ConsumeTotal.Add(2)
	ctr.ConsumeMessages.Add(7)
	ctr.SSEActive.Add(2)
	ctr.SSESessions.Add(5)
	ctr.SSEMessagesSent.Add(11)
	ctr.WSActive.Add(1)
	ctr.WSSessions.Add(4)
	ctr.WSMessagesIn.Add(6)
	ctr.WSMessagesOut.Add(8)
	ctr.WebhookSuccess.Add(9)
	ctr.WebhookFailed.Add(2)
	ctr.WebhookLatency.Observe(40 * time.Millisecond)
	ctr.PublishErrors.Add(1)
	ctr.FetchErrors.Add(2)
	ctr.SubscribeErrors.Add(3)

	h := Handler(c, func() []APIInfo {
		return []APIInfo{{ID: id, Slug: "orders", ConnectionType: "kafka"}}
	})
	fams := scrape(t, h)
	api := map[string]string{"event_api_id": id.String()}
	with := func(k, v string) map[string]string {
		return map[string]string{"event_api_id": id.String(), k: v}
	}

	for _, tc := range []struct {
		name   string
		labels map[string]string
		kind   dto.MetricType
		want   float64
	}{
		{"fuseone_event_gateway_produce_requests_total", api, dto.MetricType_COUNTER, 3},
		{"fuseone_event_gateway_produce_errors_total", api, dto.MetricType_COUNTER, 1},
		{"fuseone_event_gateway_consume_requests_total", api, dto.MetricType_COUNTER, 2},
		{"fuseone_event_gateway_consume_messages_total", api, dto.MetricType_COUNTER, 7},
		{"fuseone_event_gateway_sse_sessions", api, dto.MetricType_GAUGE, 2},
		{"fuseone_event_gateway_sse_sessions_total", api, dto.MetricType_COUNTER, 5},
		{"fuseone_event_gateway_sse_messages_total", api, dto.MetricType_COUNTER, 11},
		{"fuseone_event_gateway_websocket_sessions", api, dto.MetricType_GAUGE, 1},
		{"fuseone_event_gateway_websocket_sessions_total", api, dto.MetricType_COUNTER, 4},
		{"fuseone_event_gateway_websocket_messages_total", with("direction", "in"), dto.MetricType_COUNTER, 6},
		{"fuseone_event_gateway_websocket_messages_total", with("direction", "out"), dto.MetricType_COUNTER, 8},
		{"fuseone_event_gateway_webhook_deliveries_total", with("result", "delivered"), dto.MetricType_COUNTER, 9},
		{"fuseone_event_gateway_webhook_deliveries_total", with("result", "failed"), dto.MetricType_COUNTER, 2},
		{"fuseone_event_gateway_broker_errors_total", with("operation", "publish"), dto.MetricType_COUNTER, 1},
		{"fuseone_event_gateway_broker_errors_total", with("operation", "fetch"), dto.MetricType_COUNTER, 2},
		{"fuseone_event_gateway_broker_errors_total", with("operation", "subscribe"), dto.MetricType_COUNTER, 3},
		{"fuseone_event_gateway_event_api_info", map[string]string{
			"event_api_id": id.String(), "event_api": "orders", "connection_type": "kafka"}, dto.MetricType_GAUGE, 1},
	} {
		if got := fams[tc.name].GetType(); got != tc.kind {
			t.Errorf("%s: type %v, want %v", tc.name, got, tc.kind)
		}
		if got := value(sample(t, fams, tc.name, tc.labels)); got != tc.want {
			t.Errorf("%s%v = %v, want %v", tc.name, tc.labels, got, tc.want)
		}
	}

	hist := sample(t, fams, "fuseone_event_gateway_produce_duration_seconds", api).GetHistogram()
	if hist.GetSampleCount() != 2 {
		t.Fatalf("produce histogram count %d, want 2", hist.GetSampleCount())
	}
	if s := hist.GetSampleSum(); math.Abs(s-2.003) > 1e-9 {
		t.Fatalf("produce histogram sum %v, want 2.003", s)
	}
	buckets := map[float64]uint64{}
	for _, b := range hist.GetBucket() {
		buckets[b.GetUpperBound()] = b.GetCumulativeCount()
	}
	for bound, want := range map[float64]uint64{0.001: 0, 0.005: 1, 1: 1, 2.5: 2, 10: 2} {
		if buckets[bound] != want {
			t.Errorf("produce bucket le=%v: %d, want %d", bound, buckets[bound], want)
		}
	}
	if wh := sample(t, fams, "fuseone_event_gateway_webhook_attempt_duration_seconds", api).GetHistogram(); wh.GetSampleCount() != 1 {
		t.Fatalf("webhook histogram count %d, want 1", wh.GetSampleCount())
	}
}

// Prometheus computes rates from counters that only grow: reading them
// must not reset them.
func TestExpositionDoesNotReset(t *testing.T) {
	c := NewCollector()
	id := uuid.New()
	c.For(id).ProduceTotal.Add(4)
	c.For(id).ProduceLatency.Observe(time.Millisecond)
	h := Handler(c, nil)
	for i := 0; i < 2; i++ {
		fams := scrape(t, h)
		api := map[string]string{"event_api_id": id.String()}
		if got := value(sample(t, fams, "fuseone_event_gateway_produce_requests_total", api)); got != 4 {
			t.Fatalf("read %d: produce_requests_total %v, want 4", i, got)
		}
		if n := sample(t, fams, "fuseone_event_gateway_produce_duration_seconds", api).GetHistogram().GetSampleCount(); n != 1 {
			t.Fatalf("read %d: histogram count %d, want 1", i, n)
		}
	}
}

// Without traffic the families are still declared, so a dashboard's queries
// find their names.
func TestExpositionEmpty(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler(NewCollector(), func() []APIInfo { return nil }).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, line := range []string{
		"# TYPE fuseone_event_gateway_produce_requests_total counter",
		"# TYPE fuseone_event_gateway_produce_duration_seconds histogram",
		"# TYPE fuseone_event_gateway_sse_sessions gauge",
		"# TYPE fuseone_event_gateway_event_api_info gauge",
	} {
		if !strings.Contains(rec.Body.String(), line+"\n") {
			t.Errorf("exposition lacks %q", line)
		}
	}
	parser := expfmt.NewTextParser(model.LegacyValidation)
	if _, err := parser.TextToMetricFamilies(strings.NewReader(rec.Body.String())); err != nil {
		t.Fatalf("parse: %v", err)
	}
}

func TestExpositionEscapesLabelValues(t *testing.T) {
	c := NewCollector()
	id := uuid.New()
	fams := scrape(t, Handler(c, func() []APIInfo {
		return []APIInfo{{ID: id, Slug: "a\"b\\c\nd", ConnectionType: "nats"}}
	}))
	m := sample(t, fams, "fuseone_event_gateway_event_api_info", map[string]string{"event_api_id": id.String()})
	for _, l := range m.GetLabel() {
		if l.GetName() == "event_api" && l.GetValue() != "a\"b\\c\nd" {
			t.Fatalf("event_api label %q", l.GetValue())
		}
	}
}

func TestHistogramBounds(t *testing.T) {
	var h Histogram
	h.Observe(0)
	h.Observe(time.Millisecond)     // on the bound: le="0.001"
	h.Observe(time.Millisecond + 1) // just above
	h.Observe(time.Hour)            // above every bound
	h.Observe(-time.Second)         // a clock step: counted as 0
	s := h.snapshot()
	if s.count != 5 {
		t.Fatalf("count %d, want 5", s.count)
	}
	if s.cumulative[0] != 3 {
		t.Fatalf("le=0.001 holds %d, want 3", s.cumulative[0])
	}
	if s.cumulative[1] != 4 {
		t.Fatalf("le=0.0025 holds %d, want 4", s.cumulative[1])
	}
	if last := s.cumulative[len(s.cumulative)-1]; last != 4 {
		t.Fatalf("le=10 holds %d, want 4", last)
	}
}
