// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestDataPlanesAreFoundByCertificateSerial(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewDataPlaneRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "production")
	exp := time.Now().Add(time.Hour)

	dp, err := repo.Register(ctx, env, "edge-1", "ab01", exp)
	if err != nil {
		t.Fatal(err)
	}
	got, err := repo.BySerial(ctx, "ab01")
	if err != nil || got == nil {
		t.Fatalf("by serial: %v %v", got, err)
	}
	if got.ID != dp.ID || got.EnvironmentID != env || got.EnvironmentSlug != "production" ||
		got.Name != "edge-1" || got.RevokedAt != nil {
		t.Fatalf("got %+v", got)
	}
	if missing, err := repo.BySerial(ctx, "ffff"); err != nil || missing != nil {
		t.Fatalf("unknown serial: %v %v", missing, err)
	}
}

func TestAnActiveNameIsUniqueUntilRevoked(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewDataPlaneRepository(pool)
	ctx := context.Background()
	env, other := newEnv(t, pool, "production"), newEnv(t, pool, "staging")
	exp := time.Now().Add(time.Hour)

	if _, err := repo.Register(ctx, env, "edge-1", "01", exp); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Register(ctx, env, "edge-1", "02", exp); err == nil {
		t.Fatal("a second active edge-1 in the same environment")
	}
	if _, err := repo.Register(ctx, other, "edge-1", "03", exp); err != nil {
		t.Fatalf("same name in another environment: %v", err)
	}
	serials, err := repo.Revoke(ctx, env, "edge-1")
	if err != nil || len(serials) != 1 || serials[0] != "01" {
		t.Fatalf("revoke: %v %v", serials, err)
	}
	if dp, _ := repo.BySerial(ctx, "01"); dp == nil || dp.RevokedAt == nil {
		t.Fatalf("not marked revoked: %+v", dp)
	}
	if _, err := repo.Register(ctx, env, "edge-1", "04", exp); err != nil {
		t.Fatalf("re-issuing after a revoke: %v", err)
	}
}

func TestSeenRecordsTheLastContact(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewDataPlaneRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "production")
	dp, _ := repo.Register(ctx, env, "edge-1", "01", time.Now().Add(time.Hour))

	if err := repo.Seen(ctx, dp.ID, Contact{Revision: 7, Addr: "10.0.0.5:4431",
		Version: "0.1.0", Hostname: "host-a", StreamPorts: "9100-9199"}); err != nil {
		t.Fatal(err)
	}
	list, err := repo.List(ctx, env)
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}
	got := list[0]
	if got.LastRevision != 7 || got.LastAddr != "10.0.0.5:4431" || got.Version != "0.1.0" ||
		got.Hostname != "host-a" || got.StreamPorts != "9100-9199" || got.LastSeenAt == nil {
		t.Fatalf("got %+v", got)
	}
}

func TestRevokingIsAnnounced(t *testing.T) {
	pool, dsn := testPool(t)
	repo := NewDataPlaneRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "production")
	_, _ = repo.Register(ctx, env, "edge-1", "0a", time.Now().Add(time.Hour))

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "LISTEN "+RevokedChannel); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Revoke(ctx, env, "edge-1"); err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	n, err := conn.WaitForNotification(wctx)
	if err != nil || n.Payload != "0a" {
		t.Fatalf("notification %v %v", n, err)
	}
}

// What a data plane reports it serves is kept apart from what was sent:
// none until it reports, then the revision applied and the last refused.
func TestAppliedRecordsWhatADataPlaneServes(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewDataPlaneRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "production")
	dp, _ := repo.Register(ctx, env, "edge-1", "01", time.Now().Add(time.Hour))
	_ = repo.Seen(ctx, dp.ID, Contact{Revision: 9})

	list, _ := repo.List(ctx, env)
	if list[0].AppliedRevision != nil || list[0].AppliedAt != nil {
		t.Fatalf("before any report: %+v", list[0])
	}
	if err := repo.Applied(ctx, dp.ID, Applied{Serving: 8, Refused: 9, Error: "bad route"}); err != nil {
		t.Fatal(err)
	}
	list, _ = repo.List(ctx, env)
	got := list[0]
	if got.AppliedRevision == nil || *got.AppliedRevision != 8 || got.AppliedAt == nil ||
		got.RefusedRevision != 9 || got.ApplyError != "bad route" || got.LastRevision != 9 {
		t.Fatalf("after a refusal: %+v", got)
	}
	_ = repo.Applied(ctx, dp.ID, Applied{Serving: 10})
	again, _ := repo.BySerial(ctx, "01")
	if *again.AppliedRevision != 10 || again.RefusedRevision != 0 || again.ApplyError != "" {
		t.Fatalf("after serving: %+v", again)
	}
}
