// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
	"go.uber.org/zap"
)

// The current minute's final batch should go to the repository that collected it.
func TestCollectionPendingBatch(t *testing.T) {
	for _, scenario := range []string{"normal shutdown", "switch to external"} {
		t.Run(scenario, func(t *testing.T) {
			pool, _ := testdb.Pool(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			logger := zap.NewNop()
			proxy := repository.NewAnalyticsProxy(pool, logger)
			prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
			}))
			defer prom.Close()
			cfg := config.MetricsConfig{Enabled: true, ScrapeURL: prom.URL, ScrapeIntervalSec: 60, FlushIntervalSec: 60}
			started, stopped := make(chan struct{}), make(chan struct{})
			collection := NewMetricsCollection(ctx, func(ctx context.Context) {
				defer close(stopped)
				s := NewMetricsScraper(&cfg, proxy, nil, logger)
				s.getOrCreateAccumulator("r1", "demo").statusCounts[200] = 5
				close(started)
				s.Start(ctx)
			})
			proxy.OnMetricsSwitch(collection.Set)
			collection.Set(proxy.IsExternalMetrics())
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("collection did not start")
			}
			if scenario == "normal shutdown" {
				collection.Stop()
			} else if err := proxy.SwitchMetricsToPrometheus(ctx, repository.BackendPrometheus, prom.URL, "", "", nil); err != nil {
				t.Fatal(err)
			}
			select {
			case <-stopped:
			case <-ctx.Done():
				t.Fatal("collection did not stop")
			}
			var n int
			if err := pool.QueryRow(ctx, "SELECT COALESCE(SUM(requests_total),0) FROM metrics_1m WHERE route_id='r1'").Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 5 {
				t.Errorf("last batch missing, expected 5 requests in PostgreSQL, got %d", n)
			}
		})
	}
}
