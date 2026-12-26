// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/testdb"
)

func TestReviewSeriesWithOneRouteAndConsumer(t *testing.T) {
	t.Run("postgres", func(t *testing.T) {
		pool, _ := testdb.Pool(t)
		checkSeriesScope(t, NewMetricsRepository(pool))
	})
	t.Run("clickhouse", func(t *testing.T) {
		conn := clickHouseDB(t)
		if err := EnsureClickHouseSchema(context.Background(), conn); err != nil {
			t.Fatal(err)
		}
		checkSeriesScope(t, NewClickHouseMetricsRepository(conn))
	})
}

func checkSeriesScope(t *testing.T, r MetricsQuerier) {
	t.Helper()
	ctx := context.Background()
	prod, other := uuid.New(), uuid.New()
	ts := time.Now().UTC().Add(-time.Hour).Truncate(time.Minute)
	row := func(env uuid.UUID, n int) model.MetricsRow {
		return model.MetricsRow{Ts: ts, RouteID: "42", ConsumerName: "client", EnvironmentID: env, RequestsTotal: n, Status2xx: n, LatencyCount: n, BandwidthIngress: int64(n)}
	}
	if err := r.BatchUpsertMinute(ctx, []model.MetricsRow{row(prod, 7), row(uuid.Nil, 3), row(other, 5)}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		envs []uuid.UUID
		want int
	}{
		{"default", []uuid.UUID{prod, uuid.Nil}, 10},
		{"all", nil, 15},
		{"other", []uuid.UUID{other}, 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			points, err := r.TimeSeries(ctx, MetricsFilter{From: ts.Add(-time.Minute), To: ts.Add(time.Minute), RouteIDs: []string{"42"}, ConsumerNames: []string{"client"}, Environments: c.envs})
			if err != nil {
				t.Fatal(err)
			}
			if len(points) != 1 || points[0].RequestsTotal != c.want || points[0].BandwidthIngress != int64(c.want) {
				t.Fatalf("got %+v, want a single point with %d requests and bytes", points, c.want)
			}
		})
	}
}
