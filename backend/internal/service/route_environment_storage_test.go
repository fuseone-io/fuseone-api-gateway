// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"testing"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

func TestReviewGatewayMinuteStorage(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	std, ai := reviewGatewayScrapers(t)
	if err := repository.NewMetricsRepository(pool).BatchUpsertMinute(ctx, std.buildRows()); err != nil {
		t.Fatal(err)
	}
	if err := repository.NewAIMetricsRepository(pool).BatchUpsertMinute(ctx, ai.buildRows()); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"SELECT count(*),sum(requests_total),min(route_name) FROM metrics_1m",
		"SELECT count(*),sum(prompt_tokens),min(route_name) FROM ai_token_metrics_1m",
	} {
		var rows, total int
		var name string
		if err := pool.QueryRow(ctx, q).Scan(&rows, &total, &name); err != nil {
			t.Fatal(err)
		}
		if rows != 2 || total != 10 {
			t.Errorf("%s: got rows=%d total=%d first name=%q, want separate rows for prod (7) and stage (3)", q, rows, total, name)
		}
	}
}
