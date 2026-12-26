// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"net/http"
	"testing"
)

// A bare address and the explicit metrics path reach one listener.
func TestReviewHealthCountsAnEndpointOnce(t *testing.T) {
	gw := metricsServer(t, "/metrics", gwMetrics)
	h := gatewayHealth(context.Background(), http.DefaultClient, gw.URL+", "+gw.URL+"/metrics")
	if !h.Available || h.TotalRequests != 100 || h.Gw == nil || h.Gw.ServerErrors != 10 {
		t.Fatalf("one listener, got %+v", h)
	}
}
