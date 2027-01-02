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
	"github.com/fuseone/api-gateway/migrations"
)

// The same route ID and consumer in two environments, in one minute two
// days ago (so both rollups take it), plus a row of a source no
// environment claims (uuid.Nil).
func environmentMinutes() (prod, stage uuid.UUID, ts time.Time) {
	return uuid.New(), uuid.New(), time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Minute)
}

// Each environment keeps its own rows in every tier, and a query names
// the environments it reads.
func TestMetricsKeepEnvironmentsApart(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	repo := NewMetricsRepository(pool)
	prod, stage, ts := environmentMinutes()
	row := func(env uuid.UUID, n int) model.MetricsRow {
		return model.MetricsRow{Ts: ts, EnvironmentID: env, RouteID: "42", RouteName: "r-" + env.String()[:4],
			RequestsTotal: n, Status2xx: n, LatencySum: float64(10 * n), LatencyCount: n}
	}
	if err := repo.BatchUpsertMinute(ctx, []model.MetricsRow{row(prod, 7), row(stage, 3), row(uuid.Nil, 1)}); err != nil {
		t.Fatal(err)
	}
	// a second flush of the same minute adds to its own environment only
	if err := repo.BatchUpsertMinute(ctx, []model.MetricsRow{row(prod, 2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RollupToHour(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RollupToDay(ctx); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"metrics_1m", "metrics_1h", "metrics_1d"} {
		var rows int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 3 {
			t.Errorf("%s: %d rows, want one per environment (3)", table, rows)
		}
	}
	from, to := ts.Add(-time.Minute), ts.Add(time.Minute)
	for _, c := range []struct {
		envs []uuid.UUID
		want int64
	}{
		{[]uuid.UUID{prod}, 9},
		{[]uuid.UUID{stage}, 3},
		{[]uuid.UUID{prod, uuid.Nil}, 10},
		{nil, 13}, // no environment named: all of them
	} {
		for _, f := range []MetricsFilter{
			{Environments: c.envs, From: from, To: to},                    // metrics_1m
			{Environments: c.envs, From: ts.Add(-48 * time.Hour), To: to}, // metrics_1h
			{Environments: c.envs, RangeStr: "30d"},                       // metrics_1d
		} {
			s, err := repo.Summary(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			if s.TotalRequests != c.want {
				t.Errorf("summary of %v (%s): %d requests, want %d", c.envs, resolveTable(f), s.TotalRequests, c.want)
			}
			top, err := repo.TopRoutes(ctx, f, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(top) != 1 || top[0].RequestsTotal != c.want {
				t.Errorf("top routes of %v (%s): %+v, want one route with %d", c.envs, resolveTable(f), top, c.want)
			}
		}
	}
	points, err := repo.TimeSeries(ctx, MetricsFilter{Environments: []uuid.UUID{stage}, From: from, To: to})
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, p := range points {
		total += int64(p.RequestsTotal)
	}
	if total != 3 {
		t.Errorf("stage time series: %d requests, want 3 (%+v)", total, points)
	}
}

func TestAIMetricsKeepEnvironmentsApart(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	repo := NewAIMetricsRepository(pool)
	prod, stage, _ := environmentMinutes()
	// the AI rollups read only their last two hours and two days
	now := time.Now().UTC()
	minute := now.Truncate(time.Hour).Add(-30 * time.Minute)
	hour := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).Add(-20 * time.Hour)
	row := func(env uuid.UUID, n int) model.AITokenRow {
		return model.AITokenRow{Ts: minute, EnvironmentID: env, RouteID: "42", Provider: "demo", Model: "m",
			PromptTokens: n, TotalTokens: n}
	}
	if err := repo.BatchUpsertMinute(ctx, []model.AITokenRow{row(prod, 7), row(stage, 3)}); err != nil {
		t.Fatal(err)
	}
	for env, n := range map[uuid.UUID]int{prod: 7, stage: 3} {
		if _, err := pool.Exec(ctx, `INSERT INTO ai_token_metrics_1h
			(ts, environment_id, route_id, provider, model, prompt_tokens, total_tokens)
			VALUES ($1, $2, '42', 'demo', 'm', $3, $3)`, hour, env, n); err != nil {
			t.Fatal(err)
		}
	}
	// Roll up the seeded hour before producing another one from the minute.
	// During the first UTC hour both fixtures belong to the previous day.
	if _, err := repo.RollupToDay(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RollupToHour(ctx); err != nil {
		t.Fatal(err)
	}
	for table, want := range map[string]int{"ai_token_metrics_1m": 2, "ai_token_metrics_1h": 4, "ai_token_metrics_1d": 2} {
		var rows int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != want {
			t.Errorf("%s: %d rows, want %d (one per environment and time)", table, rows, want)
		}
	}
	for env, want := range map[uuid.UUID]int64{prod: 7, stage: 3} {
		for _, f := range []MetricsFilter{
			{Environments: []uuid.UUID{env}, From: minute.Add(-time.Minute), To: minute.Add(time.Minute)},
			{Environments: []uuid.UUID{env}, From: minute.Add(-time.Hour), To: minute.Add(24 * time.Hour)},
			{Environments: []uuid.UUID{env}, RangeStr: "30d"},
		} {
			s, err := repo.Summary(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			if s.TotalPrompt != want {
				t.Errorf("summary %+v: %d prompt tokens, want %d", f, s.TotalPrompt, want)
			}
			models, err := repo.TopModels(ctx, f, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(models) != 1 || models[0].TotalTokens != want {
				t.Errorf("top models %+v: %+v, want one with %d tokens", f, models, want)
			}
		}
	}
}

func resolveTable(f MetricsFilter) string {
	table, _, _ := resolveFilter(f)
	return table
}

// Going down sums the rows the environments kept apart, so the earlier
// keys hold again; going up again gives every row the nil environment.
func TestMetricsEnvironmentMigrationDown(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	prod, stage, ts := environmentMinutes()
	if err := NewMetricsRepository(pool).BatchUpsertMinute(ctx, []model.MetricsRow{
		{Ts: ts, EnvironmentID: prod, RouteID: "42", RequestsTotal: 7},
		{Ts: ts, EnvironmentID: stage, RouteID: "42", RequestsTotal: 3},
	}); err != nil {
		t.Fatal(err)
	}
	if err := NewAIMetricsRepository(pool).BatchUpsertMinute(ctx, []model.AITokenRow{
		{Ts: ts, EnvironmentID: prod, RouteID: "42", PromptTokens: 7},
		{Ts: ts, EnvironmentID: stage, RouteID: "42", PromptTokens: 3},
	}); err != nil {
		t.Fatal(err)
	}
	run := func(name string) {
		t.Helper()
		sql, err := migrations.FS.ReadFile("000052_metrics_environment." + name + ".sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	run("down")
	for q, want := range map[string]int{
		"SELECT count(*), sum(requests_total) FROM metrics_1m":         10,
		"SELECT count(*), sum(prompt_tokens) FROM ai_token_metrics_1m": 10,
	} {
		var rows, total int
		if err := pool.QueryRow(ctx, q).Scan(&rows, &total); err != nil {
			t.Fatal(err)
		}
		if rows != 1 || total != want {
			t.Errorf("%s: %d rows, total %d, want 1 row of %d", q, rows, total, want)
		}
	}
	run("up")
	var nilRows int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM metrics_1m WHERE environment_id = $1", uuid.Nil).Scan(&nilRows); err != nil {
		t.Fatal(err)
	}
	if nilRows != 1 {
		t.Errorf("after going up again: %d rows of the nil environment, want 1", nilRows)
	}
}
