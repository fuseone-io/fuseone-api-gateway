// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"testing"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
)

// A single configured source belongs to prod. Adding another deployment of
// the same API must not relabel prod traffic or erase its reverse lookup.
func TestReviewRouteNamesAcrossEnvironments(t *testing.T) {
	ctx := context.Background()
	prod, _, pc := newRoutesEnv(t, "prod", map[string]string{"orders": "prod-id"}, true)
	stage, _, sc := newRoutesEnv(t, "stage", map[string]string{"orders": "stage-id"}, false)
	count, url := routeSource(t, "prod-id")
	prod.MetricsURL = url
	log := zap.NewNop()
	r := NewRouteNameResolver(nil, log)
	r.SetEnvironments(policyEnvs{prod, stage}, adminClients{prod.ID: pc, stage.ID: sc})
	r.Refresh(ctx)
	for _, id := range []string{"prod-id", "stage-id"} {
		if got := r.ReverseLookup(id); got != "orders" {
			t.Errorf("ReverseLookup(%q) = %q, want orders", id, got)
		}
	}
	cfg := &config.MetricsConfig{ScrapeURL: url}
	std := NewMetricsScraper(cfg, nil, nil, log)
	std.UseResolver(r)
	ai := NewAIMetricsScraper(cfg, nil, nil, r, log)
	for _, v := range []int64{10, 17} {
		count.Store(v)
		if err := std.scrapeOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if err := ai.scrapeOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if rows := std.buildRows(); len(rows) != 1 || rows[0].RouteID != "prod-id" || rows[0].RouteName != "orders" ||
		rows[0].EnvironmentID != prod.ID || rows[0].RequestsTotal != 7 {
		t.Errorf("7 requests, prod only: %+v", rows)
	}
	if rows := ai.buildRows(); len(rows) != 1 || rows[0].RouteID != "prod-id" || rows[0].RouteName != "orders" ||
		rows[0].EnvironmentID != prod.ID || rows[0].PromptTokens != 7 {
		t.Errorf("7 tokens, prod only: %+v", rows)
	}
}
