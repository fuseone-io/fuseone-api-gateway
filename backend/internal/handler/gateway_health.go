// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
)

const (
	engineGw     = "fuseone-gw"
	engineAPISIX = "apisix"
	// maxHealthScrapes is how many metrics endpoints are read at once.
	maxHealthScrapes = 4
	// noGatewayMetrics is said of an endpoint that answers without them.
	noGatewayMetrics = "no gateway metrics at this URL (neither fuseone-gw's nor the older gateway's)"
	// apisixMetricsPath is where APISIX serves its metrics, for a metrics
	// URL given without a path.
	apisixMetricsPath = "/apisix/prometheus/metrics"
)

// healthDeadline bounds a whole health read, whatever the number of
// sources: those not read by then are reported as not answering.
var healthDeadline = 10 * time.Second

// GatewayHealthReport is an environment's gateways as their metrics show
// them: one source per metrics URL, then what they add up to.
type GatewayHealthReport struct {
	// Some source answered with a gateway's metrics.
	Available bool `json:"available"`
	// Some did, others did not: the figures are those of the first.
	Partial   bool   `json:"partial,omitempty"`
	Message   string `json:"message,omitempty"`
	LatencyMs int64  `json:"latency_ms,omitempty"`
	// fuseone-gw when any source is one, else apisix.
	Engine  string         `json:"engine,omitempty"`
	Sources []HealthSource `json:"sources,omitempty"`
	// Requests served, all sources.
	TotalRequests int64 `json:"total_requests"`
	// fuseone-gw's own figures, when a source is fuseone-gw.
	Gw *GwHealth `json:"gw,omitempty"`
	// APISIX's, when a source is APISIX.
	Connections   map[string]int64 `json:"connections,omitempty"`
	EtcdReachable *bool            `json:"etcd_reachable,omitempty"`
	SharedMemory  *SharedMemory    `json:"shared_memory,omitempty"`
	Node          *HealthNode      `json:"node,omitempty"`
}

// HealthSource is one metrics URL and how reading it went.
type HealthSource struct {
	URL       string `json:"url"`
	Available bool   `json:"available"`
	Engine    string `json:"engine,omitempty"`
	Message   string `json:"message,omitempty"`
	LatencyMs int64  `json:"latency_ms"`
}

// GwHealth is what fuseone-gw's metrics tell, added over its sources.
type GwHealth struct {
	TotalRequests int64 `json:"total_requests"`
	ServerErrors  int64 `json:"server_errors"`
	// The highest control plane revision a source serves; nil when none
	// reports it (an older fuseone-gw).
	ControlPlaneRevision *int64 `json:"control_plane_revision"`
	ReloadErrors         int64  `json:"reload_errors"`
	StreamConnections    int64  `json:"stream_connections"`
	LogStorePending      int64  `json:"logstore_pending"`
}

type SharedMemory struct {
	CapacityMB float64 `json:"capacity_mb"`
	UsedMB     float64 `json:"used_mb"`
	FreeMB     float64 `json:"free_mb"`
	UsedPct    float64 `json:"used_pct"`
}

type HealthNode struct {
	Hostname string `json:"hostname"`
	Version  string `json:"version"`
}

// metricsURL is u as given, or with APISIX's metrics path when it has none.
func metricsURL(u string) string {
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Path != "" && parsed.Path != "/") {
		return u
	}
	return strings.TrimRight(u, "/") + apisixMetricsPath
}

type scrapedHealth struct {
	source   HealthSource
	families map[string]*dto.MetricFamily
}

// gatewayHealth reads each metrics URL of a comma-separated list, a few at
// a time, each within the client's timeout, and adds up what they show.
func gatewayHealth(ctx context.Context, client *http.Client, urls string) GatewayHealthReport {
	ctx, cancel := context.WithTimeout(ctx, healthDeadline)
	defer cancel()
	var list []string
	for _, u := range strings.Split(urls, ",") {
		if u = strings.TrimSpace(u); u != "" {
			list = append(list, u)
		}
	}
	got := make([]scrapedHealth, len(list))
	// A few workers take the sources in the list's order.
	next := make(chan int, len(list))
	for i := range list {
		next <- i
	}
	close(next)
	var wg sync.WaitGroup
	for w := 0; w < min(maxHealthScrapes, len(list)); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				if ctx.Err() != nil {
					got[i] = scrapedHealth{source: HealthSource{URL: list[i],
						Message: "not read within " + healthDeadline.String()}}
					continue
				}
				got[i] = scrapeHealth(ctx, client, list[i])
			}
		}()
	}
	wg.Wait()

	var h GatewayHealthReport
	var reasons []string
	for _, s := range got {
		h.Sources = append(h.Sources, s.source)
		if !s.source.Available {
			reasons = append(reasons, s.source.Message)
			continue
		}
		if !h.Available || s.source.LatencyMs > h.LatencyMs {
			h.LatencyMs = s.source.LatencyMs
		}
		h.Available = true
		switch s.source.Engine {
		case engineGw:
			h.Engine = engineGw
			addGw(&h, s.families)
		case engineAPISIX:
			if h.Engine == "" {
				h.Engine = engineAPISIX
			}
			addAPISIX(&h, s.families)
		}
	}
	h.Partial = h.Available && len(reasons) > 0
	if !h.Available {
		h.Message = strings.Join(reasons, "; ")
		if h.Message == "" {
			h.Message = "No metrics URL configured for this environment"
		}
	}
	return h
}

func scrapeHealth(ctx context.Context, client *http.Client, u string) scrapedHealth {
	s := scrapedHealth{source: HealthSource{URL: u}}
	fail := func(format string, args ...any) scrapedHealth {
		s.source.Message = fmt.Sprintf(format, args...)
		return s
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metricsURL(u), nil)
	if err != nil {
		return fail("Invalid metrics URL: %s", err)
	}
	start := time.Now()
	resp, err := client.Do(req)
	s.source.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		return fail("Metrics unreachable: %s", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fail("Metrics returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parser expfmt.TextParser
	families, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		return fail("Failed to parse metrics: %s", err)
	}
	for name := range families {
		if strings.HasPrefix(name, "fuseone_gw_") {
			s.source.Engine = engineGw
			break
		}
		if strings.HasPrefix(name, "apisix_") {
			s.source.Engine = engineAPISIX
		}
	}
	if s.source.Engine == "" {
		return fail(noGatewayMetrics)
	}
	s.families = families
	s.source.Available = true
	return s
}

func gauge(families map[string]*dto.MetricFamily, name string) (sum, highest float64) {
	fam, ok := families[name]
	if !ok {
		return 0, 0
	}
	for _, m := range fam.Metric {
		var v float64
		switch {
		case m.Gauge != nil:
			v = m.Gauge.GetValue()
		case m.Counter != nil:
			v = m.Counter.GetValue()
		}
		sum += v
		highest = math.Max(highest, v)
	}
	return sum, highest
}

func addGw(h *GatewayHealthReport, families map[string]*dto.MetricFamily) {
	if h.Gw == nil {
		h.Gw = &GwHealth{}
	}
	g := h.Gw
	if fam, ok := families["fuseone_gw_requests_total"]; ok {
		for _, m := range fam.Metric {
			if m.Counter == nil {
				continue
			}
			n := int64(m.Counter.GetValue())
			g.TotalRequests += n
			h.TotalRequests += n
			if strings.HasPrefix(promLabel(m.Label, "status"), "5") {
				g.ServerErrors += n
			}
		}
	}
	if _, ok := families["fuseone_gw_control_plane_revision"]; ok {
		_, highest := gauge(families, "fuseone_gw_control_plane_revision")
		if rev := int64(highest); g.ControlPlaneRevision == nil || rev > *g.ControlPlaneRevision {
			g.ControlPlaneRevision = &rev
		}
	}
	if fam, ok := families["fuseone_gw_config_reloads_total"]; ok {
		for _, m := range fam.Metric {
			if m.Counter != nil && promLabel(m.Label, "result") == "error" {
				g.ReloadErrors += int64(m.Counter.GetValue())
			}
		}
	}
	streams, _ := gauge(families, "fuseone_gw_stream_active_connections")
	g.StreamConnections += int64(streams)
	pending, _ := gauge(families, "fuseone_gw_logstore_pending_records")
	g.LogStorePending += int64(pending)
}

// addAPISIX reads APISIX's system metrics: connections, etcd, shared
// memory, node and requests.
func addAPISIX(h *GatewayHealthReport, families map[string]*dto.MetricFamily) {
	if fam, ok := families["apisix_nginx_http_current_connections"]; ok {
		if h.Connections == nil {
			h.Connections = map[string]int64{}
		}
		for _, m := range fam.Metric {
			if state := promLabel(m.Label, "state"); state != "" && m.Gauge != nil {
				h.Connections[state] += int64(m.Gauge.GetValue())
			}
		}
	}
	if fam, ok := families["apisix_etcd_reachable"]; ok {
		for _, m := range fam.Metric {
			if m.Gauge != nil {
				up := m.Gauge.GetValue() == 1 && (h.EtcdReachable == nil || *h.EtcdReachable)
				h.EtcdReachable = &up
			}
		}
	}
	capacity, _ := gauge(families, "apisix_shared_dict_capacity_bytes")
	free, _ := gauge(families, "apisix_shared_dict_free_space_bytes")
	if capacity > 0 {
		mb := func(b float64) float64 { return math.Round(b/1024/1024*10) / 10 }
		h.SharedMemory = &SharedMemory{
			CapacityMB: mb(capacity),
			UsedMB:     mb(capacity - free),
			FreeMB:     mb(free),
			UsedPct:    math.Round(((capacity-free)/capacity)*1000) / 10,
		}
	}
	if fam, ok := families["apisix_node_info"]; ok {
		for _, m := range fam.Metric {
			hostname, version := promLabel(m.Label, "hostname"), promLabel(m.Label, "version")
			if hostname != "" || version != "" {
				h.Node = &HealthNode{Hostname: hostname, Version: version}
			}
		}
	}
	total, _ := gauge(families, "apisix_http_requests_total")
	h.TotalRequests += int64(total)
}

func promLabel(labels []*dto.LabelPair, name string) string {
	for _, lp := range labels {
		if lp.GetName() == name {
			return lp.GetValue()
		}
	}
	return ""
}
