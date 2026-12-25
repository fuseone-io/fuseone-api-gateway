// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Each report replaces the data plane's last one; an environment's list
// holds its unrevoked data planes that ever reported.
func TestDataPlaneHealthIsTheLastReportOfEachLiveDataPlane(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewDataPlaneRepository(pool)
	ctx := context.Background()
	env, other := newEnv(t, pool, "production"), newEnv(t, pool, "staging")
	exp := time.Now().Add(time.Hour)
	a, _ := repo.Register(ctx, env, "edge-1", "a1", exp)
	b, _ := repo.Register(ctx, env, "edge-2", "b2", exp)
	_, _ = repo.Register(ctx, env, "edge-3", "c3", exp) // never reports
	s, _ := repo.Register(ctx, other, "edge-1", "d4", exp)

	if got, err := repo.Health(ctx, env); err != nil || len(got) != 0 {
		t.Fatalf("before any report: %+v %v", got, err)
	}
	first := []HealthChecker{{Owner: "upstreams/u1", Type: "http",
		Nodes: []HealthNode{{Host: "10.0.0.1", Port: 80, Status: "healthy", Success: 1}}}}
	later := []HealthChecker{{Owner: "upstreams/u1", Type: "http",
		Nodes: []HealthNode{{Host: "10.0.0.1", Port: 80, Status: "unhealthy", TCPFailure: 2}}}}
	for _, w := range []struct {
		id       uuid.UUID
		checkers []HealthChecker
	}{{a.ID, first}, {a.ID, later}, {b.ID, nil}, {s.ID, first}} {
		if err := repo.RecordHealth(ctx, w.id, w.checkers); err != nil {
			t.Fatal(err)
		}
	}
	got, err := repo.Health(ctx, env)
	if err != nil || len(got) != 2 {
		t.Fatalf("health %+v %v", got, err)
	}
	if got[0].Name != "edge-1" || !reflect.DeepEqual(got[0].Checkers, later) || got[0].ReportedAt.IsZero() {
		t.Fatalf("edge-1: %+v", got[0])
	}
	if got[1].Name != "edge-2" || len(got[1].Checkers) != 0 {
		t.Fatalf("edge-2: %+v", got[1])
	}
	if _, err := repo.Revoke(ctx, env, "edge-2"); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.Health(ctx, env); len(got) != 1 {
		t.Fatalf("a revoked data plane is listed: %+v", got)
	}
}
