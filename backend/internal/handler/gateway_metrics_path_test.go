// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/fuseone/api-gateway/internal/gatewaymetrics"
)

func TestReviewGatewayMetricsPath(t *testing.T) {
	gw := metricsServer(t, "/metrics", gwMetrics)
	for _, suffix := range []string{"", "/", "?instance=one", "/?instance=two", "/metrics"} {
		h := gatewayHealth(context.Background(), http.DefaultClient, gw.URL+suffix)
		if !h.Available || h.Engine != engineGw || h.TotalRequests != 100 {
			t.Errorf("URL suffix %q, health %+v", suffix, h)
		}
	}
	for from, want := range map[string]string{
		"http://test:9091?x=1":       "http://test:9091/metrics?x=1",
		"http://test:9091/?x=1":      "http://test:9091/metrics?x=1",
		"http://test:9091/other?x=1": "http://test:9091/other?x=1",
	} {
		if got := gatewaymetrics.URL(from); got != want {
			t.Errorf("metricsURL(%q)=%q, want %q", from, got, want)
		}
	}
}
