// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Package gatewaymetrics keeps health checks, route attribution and both
// scrapers in agreement about the endpoints of a data plane.
package gatewaymetrics

import (
	"errors"
	"net/url"
	"strings"

	dto "github.com/prometheus/client_model/go"
)

// URL supplies the data plane's default path. Keep custom paths and queries.
func URL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.EscapedPath() != "" && u.EscapedPath() != "/") {
		return raw
	}
	u.Path = "/metrics"
	return u.String()
}

// Sources keeps the first spelling of each endpoint for display. Multiple
// addresses for the same default path must not add the same counters twice.
func Sources(list string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, raw := range strings.Split(list, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		key := URL(raw)
		if !seen[key] {
			out = append(out, raw)
			seen[key] = true
		}
	}
	return out
}

// Validate distinguishes an idle data plane (gauges but no traffic yet)
// from an unrelated or retired endpoint. A failed read preserves counter
// baselines and cannot establish a first sample for either scraper.
func Validate(families map[string]*dto.MetricFamily) error {
	older := false
	for name := range families {
		if strings.HasPrefix(name, "fuseone_gw_") {
			return nil
		}
		older = older || strings.HasPrefix(name, "apisix_")
	}
	if older {
		return errors.New("this URL serves the older gateway's metrics, which are no longer read: point it at a data plane's /metrics")
	}
	return errors.New("no gateway metrics at this URL")
}
