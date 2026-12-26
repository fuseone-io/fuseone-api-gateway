// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const gwMetrics = `# TYPE fuseone_gw_requests_total counter
fuseone_gw_requests_total{route="1",status="200"} 90
fuseone_gw_requests_total{route="1",status="502"} 4
fuseone_gw_requests_total{route="2",status="503"} 6
# TYPE fuseone_gw_control_plane_revision gauge
fuseone_gw_control_plane_revision 12
# TYPE fuseone_gw_config_reloads_total counter
fuseone_gw_config_reloads_total{result="ok"} 5
fuseone_gw_config_reloads_total{result="error"} 1
# TYPE fuseone_gw_stream_active_connections gauge
fuseone_gw_stream_active_connections 3
# TYPE fuseone_gw_logstore_pending_records gauge
fuseone_gw_logstore_pending_records 40
`

const apisixMetrics = `# TYPE apisix_etcd_reachable gauge
apisix_etcd_reachable 1
# TYPE apisix_http_requests_total gauge
apisix_http_requests_total 77
# TYPE apisix_node_info gauge
apisix_node_info{hostname="a1",version="3.15.0"} 1
`

func metricsServer(t *testing.T, path, body string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	return s
}

// fuseone-gw's own metrics: its requests, errors, control plane revision
// and queues. Nothing about etcd, which it does not use.
func TestGatewayHealth_ReadsFuseoneGw(t *testing.T) {
	gw := metricsServer(t, "/metrics", gwMetrics)
	h := gatewayHealth(context.Background(), http.DefaultClient, gw.URL+"/metrics")
	if !h.Available || h.Engine != engineGw {
		t.Fatalf("health: %+v", h)
	}
	g := h.Gw
	if g == nil || g.TotalRequests != 100 || g.ServerErrors != 10 || g.ControlPlaneRevision == nil || *g.ControlPlaneRevision != 12 ||
		g.ReloadErrors != 1 || g.StreamConnections != 3 || g.LogStorePending != 40 {
		t.Fatalf("gw: %+v", g)
	}
}

// The older gateway's metrics are no longer read: an environment whose
// metrics URL still names one is told to point it at a data plane, and the
// path given is still the one read.
func TestGatewayHealth_OlderGatewayIsNotRead(t *testing.T) {
	ax := metricsServer(t, "/apisix/prometheus/metrics", apisixMetrics)
	h := gatewayHealth(context.Background(), http.DefaultClient, ax.URL+"/apisix/prometheus/metrics")
	if h.Available || h.Engine != "" || h.TotalRequests != 0 || !strings.Contains(h.Message, "older gateway") || !strings.Contains(h.Message, "/metrics") {
		t.Fatalf("older gateway: %+v", h)
	}
	raw, _ := json.Marshal(h)
	for _, gone := range []string{"etcd_reachable", "shared_memory", "connections", "node"} {
		if strings.Contains(string(raw), `"`+gone+`"`) {
			t.Errorf("report still carries %s: %s", gone, raw)
		}
	}
}

// Each source is read at once, each with its own deadline: a slow one is
// reported as such, and does not hold the others.
func TestGatewayHealth_SourcesInParallelWithATimeout(t *testing.T) {
	gw := metricsServer(t, "/metrics", gwMetrics)
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	client := &http.Client{Timeout: 300 * time.Millisecond}
	start := time.Now()
	h := gatewayHealth(context.Background(), client, slow.URL+"/metrics, "+gw.URL+"/metrics")
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("took %v", took)
	}
	if !h.Available || len(h.Sources) != 2 {
		t.Fatalf("health: %+v", h)
	}
	if h.Sources[0].Available || h.Sources[0].Message == "" {
		t.Errorf("slow source: %+v", h.Sources[0])
	}
	if !h.Sources[1].Available || h.Gw == nil || h.Gw.TotalRequests != 100 {
		t.Errorf("gw source: %+v / %+v", h.Sources[1], h.Gw)
	}
}

// Several replicas: their counts are added.
func TestGatewayHealth_ReplicasAreAdded(t *testing.T) {
	a := metricsServer(t, "/metrics", gwMetrics)
	b := metricsServer(t, "/metrics", gwMetrics)
	h := gatewayHealth(context.Background(), http.DefaultClient, a.URL+"/metrics,"+b.URL+"/metrics")
	if h.Gw == nil || h.Gw.TotalRequests != 200 || h.Gw.StreamConnections != 6 {
		t.Fatalf("gw: %+v", h.Gw)
	}
}

// No source answers: unavailable, with why.
func TestGatewayHealth_NothingAnswers(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	h := gatewayHealth(context.Background(), http.DefaultClient, down.URL+"/metrics")
	if h.Available || !strings.Contains(h.Message, "503") {
		t.Fatalf("health: %+v", h)
	}
}

// At most a few sources are read at a time.
func TestGatewayHealth_BoundedParallelism(t *testing.T) {
	var now, most atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := now.Add(1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		now.Add(-1)
		_, _ = w.Write([]byte(gwMetrics))
	}))
	defer s.Close()
	var sources []string
	for i := 0; i < 12; i++ {
		sources = append(sources, fmt.Sprintf("%s/metrics?dp=%d", s.URL, i))
	}
	urls := strings.Join(sources, ",")
	h := gatewayHealth(context.Background(), http.DefaultClient, urls)
	if len(h.Sources) != 12 || !h.Available {
		t.Fatalf("health: %+v", h)
	}
	if most.Load() > maxHealthScrapes {
		t.Fatalf("%d at once, at most %d", most.Load(), maxHealthScrapes)
	}
}

// An answer without a gateway's metrics is not a gateway at rest: it is
// unusable, and says so. Only usable sources count, and a mix is partial.
func TestGatewayHealth_OnlyGatewayMetricsCount(t *testing.T) {
	empty := metricsServer(t, "/metrics", "")
	other := metricsServer(t, "/metrics", "# TYPE process_uptime_seconds gauge\nprocess_uptime_seconds 140\n")
	gw := metricsServer(t, "/metrics", gwMetrics)
	for _, u := range []string{empty.URL + "/metrics", other.URL + "/metrics"} {
		h := gatewayHealth(context.Background(), http.DefaultClient, u)
		if h.Available || h.Engine != "" || !strings.Contains(h.Message, "no gateway metrics") {
			t.Errorf("%s: %+v", u, h)
		}
	}
	h := gatewayHealth(context.Background(), http.DefaultClient, other.URL+"/metrics,"+gw.URL+"/metrics")
	if !h.Available || !h.Partial || h.TotalRequests != 100 {
		t.Fatalf("one usable of two: %+v", h)
	}
	if h.Sources[0].Available || h.Sources[0].Message == "" {
		t.Errorf("unusable source: %+v", h.Sources[0])
	}
}

// fuseone-gw at rest: its gauges are there, its counters not yet; that
// is a real zero. One from before the control plane revision gauge does
// not report it (nil), rather than 0.
func TestGatewayHealth_AnIdleGwIsZeroNotUnknown(t *testing.T) {
	idle := metricsServer(t, "/metrics", "# TYPE fuseone_gw_config_revision gauge\nfuseone_gw_config_revision 1\n")
	h := gatewayHealth(context.Background(), http.DefaultClient, idle.URL+"/metrics")
	if !h.Available || h.Engine != engineGw || h.Gw == nil || h.Gw.TotalRequests != 0 {
		t.Fatalf("idle gw: %+v", h)
	}
	if h.Gw.ControlPlaneRevision != nil {
		t.Errorf("control plane revision not reported, got %v", *h.Gw.ControlPlaneRevision)
	}
	full := gatewayHealth(context.Background(), http.DefaultClient, metricsServer(t, "/metrics", gwMetrics).URL+"/metrics")
	if full.Gw.ControlPlaneRevision == nil || *full.Gw.ControlPlaneRevision != 12 {
		t.Errorf("control plane revision: %+v", full.Gw)
	}
}

// However many sources, the answer comes within one deadline: those not
// read by then are reported as such, the others are used.
func TestGatewayHealth_OneDeadlineForAll(t *testing.T) {
	old := healthDeadline
	healthDeadline = 300 * time.Millisecond
	defer func() { healthDeadline = old }()
	gw := metricsServer(t, "/metrics", gwMetrics)
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	urls := []string{gw.URL + "/metrics"}
	for i := 0; i < 8; i++ {
		urls = append(urls, fmt.Sprintf("%s/metrics?dp=%d", slow.URL, i))
	}
	start := time.Now()
	h := gatewayHealth(context.Background(), &http.Client{Timeout: 5 * time.Second}, strings.Join(urls, ","))
	if took := time.Since(start); took > time.Second {
		t.Fatalf("took %v", took)
	}
	if !h.Available || !h.Partial || h.Gw == nil || h.Gw.TotalRequests != 100 || len(h.Sources) != 9 {
		t.Fatalf("health: %+v", h)
	}
	for _, s := range h.Sources[1:] {
		if s.Available || s.Message == "" {
			t.Errorf("slow source: %+v", s)
		}
	}
}
