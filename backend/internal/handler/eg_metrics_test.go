// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/testdb"
)

func egMetricsRouter(h *EGMetricsHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/event-apis/:id/metrics", h.TimeSeries)
	r.GET("/event-apis/:id/metrics/summary", h.Summary)
	return r
}

// Each Event Gateway replica writes its own rows: the charts add them up.
func TestEGMetricsAddsUpReplicas(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	var conn, api string
	if err := pool.QueryRow(ctx, `INSERT INTO kafka_connections (name, brokers) VALUES ('k', '{k:9092}') RETURNING id`).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO event_apis (name, slug, kafka_connection_id, topic_name)
		VALUES ('orders', 'orders', $1, 'orders') RETURNING id`, conn).Scan(&api); err != nil {
		t.Fatal(err)
	}
	first := time.Now().UTC().Truncate(time.Minute).Add(-2 * time.Minute)
	second := first.Add(time.Minute)
	if _, err := pool.Exec(ctx, `INSERT INTO event_gateway_metrics
		(ts, event_api_id, instance, produce_total, produce_errors, produce_latency_us, sse_connections, ws_messages_in, webhook_success)
		VALUES ($1, $3, 'eg-0', 3, 1, 3000, 2, 5, 1),
		       ($1, $3, 'eg-1', 1, 0, 5000, 1, 0, 2),
		       ($2, $3, 'eg-0', 4, 0, 4000, 1, 1, 0)`, first, second, api); err != nil {
		t.Fatal(err)
	}
	r := egMetricsRouter(NewEGMetricsHandler(pool, zap.NewNop()))

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/event-apis/"+api+"/metrics?range=1h", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("time series: %d %s", rec.Code, rec.Body)
	}
	var series struct {
		Data []egMetricsRow `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &series); err != nil {
		t.Fatal(err)
	}
	if len(series.Data) != 2 {
		t.Fatalf("%d points, want 2: %s", len(series.Data), rec.Body)
	}
	p := series.Data[0]
	if !p.Ts.Equal(first) || p.ProduceTotal != 4 || p.ProduceErrors != 1 || p.SSEConnections != 3 ||
		p.WSMessagesIn != 5 || p.WebhookSuccess != 3 {
		t.Fatalf("first minute %+v", p)
	}
	// (3000 + 5000) us over 4 requests: 2 ms each.
	if math.Abs(p.ProduceLatency-2) > 1e-9 {
		t.Fatalf("first minute latency %v ms, want 2", p.ProduceLatency)
	}
	if q := series.Data[1]; q.ProduceTotal != 4 || math.Abs(q.ProduceLatency-1) > 1e-9 || q.SSEConnections != 1 {
		t.Fatalf("second minute %+v", q)
	}

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/event-apis/"+api+"/metrics/summary?range=1h", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("summary: %d %s", rec.Code, rec.Body)
	}
	var summary struct {
		Data egMetricsSummary `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	s := summary.Data
	// Peak sessions: the most open in one minute, every replica's together.
	if s.ProduceTotal != 8 || s.ProduceErrors != 1 || s.SSEConnections != 3 || s.WSMessagesIn != 6 || s.WebhookSuccess != 3 {
		t.Fatalf("summary %+v", s)
	}
	// 12000 us over 8 requests.
	if math.Abs(s.ProduceLatency-1.5) > 1e-9 {
		t.Fatalf("summary latency %v ms, want 1.5", s.ProduceLatency)
	}
}

func TestEGMetricsRefusesABadID(t *testing.T) {
	pool, _ := testdb.Pool(t)
	r := egMetricsRouter(NewEGMetricsHandler(pool, zap.NewNop()))
	for _, path := range []string{"/event-apis/nope/metrics", "/event-apis/nope/metrics/summary"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", path, rec.Code)
		}
	}
}
