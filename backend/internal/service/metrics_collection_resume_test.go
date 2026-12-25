// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"fmt"
	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
	"go.uber.org/zap"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestResumeOnPostgres(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	logger := zap.NewNop()
	proxy := repository.NewAnalyticsProxy(pool, logger)
	var n atomic.Int64
	samples := make(chan int64, 32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
			return
		}
		val := n.Load()
		fmt.Fprintln(w, "# TYPE fuseone_gw_http_status_total counter")
		fmt.Fprintf(w, `fuseone_gw_http_status_total{code="200",route="r1",service="s1",consumer="alice",node="local"} %d`+"\n", val)
		samples <- val
	}))
	defer srv.Close()
	cfg := config.MetricsConfig{Enabled: true, ScrapeURL: srv.URL + "/metrics", ScrapeIntervalSec: 1, FlushIntervalSec: 1}
	external := func(typ repository.AnalyticsBackendType) {
		t.Helper()
		if err := proxy.SwitchMetricsToPrometheus(ctx, typ, srv.URL, "", "", nil); err != nil {
			t.Fatal(err)
		}
	}
	external(repository.BackendPrometheus)
	stopped := make(chan struct{}, 4)
	c := NewMetricsCollection(ctx, func(ctx context.Context) {
		defer func() { stopped <- struct{}{} }()
		NewMetricsScraper(&cfg, proxy, nil, logger).Start(ctx)
	})
	defer c.Stop()
	proxy.OnMetricsSwitch(c.Set)
	c.Set(proxy.IsExternalMetrics())
	for i, base := range []int64{30, 10000} {
		n.Store(base)
		proxy.SwitchMetricsToPostgreSQL()
		select {
		case x := <-samples:
			if x != base {
				t.Fatalf("sample: %d, expected %d", x, base)
			}
		case <-ctx.Done():
			t.Fatal("no scrape")
		}
		n.Add(4)
		want := 4 * (i + 1)
		for {
			var got int
			if err := pool.QueryRow(ctx, "SELECT COALESCE(SUM(requests_total),0) FROM metrics_1m WHERE route_id='r1' AND consumer_name='alice'").Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got == want {
				break
			}
			if got > want {
				t.Fatalf("counted requests while external was selected: %d, want %d", got, want)
			}
			time.Sleep(75 * time.Millisecond)
		}
		external(repository.BackendVictoriaMetrics)
		select {
		case <-stopped:
		case <-ctx.Done():
			t.Fatal("collection did not stop")
		}
		for len(samples) > 0 {
			<-samples
		}
	}
}
