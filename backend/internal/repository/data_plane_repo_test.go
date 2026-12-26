// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"slices"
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

	_ = repo.Opened(ctx, dp.ID, Contact{Stream: "s1", Addr: "10.0.0.5:4431"})
	if err := repo.Seen(ctx, dp.ID, Contact{Stream: "s1", Revision: 7, Addr: "10.0.0.5:4431",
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
// none until it reports on its stream, then the revision applied and the
// last refused.
func TestAppliedRecordsWhatADataPlaneServes(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewDataPlaneRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "production")
	dp, _ := repo.Register(ctx, env, "edge-1", "01", time.Now().Add(time.Hour))
	if err := repo.Opened(ctx, dp.ID, Contact{Stream: "s1", Revision: 9, Addr: "10.0.0.5:4431"}); err != nil {
		t.Fatal(err)
	}

	list, _ := repo.List(ctx, env)
	if list[0].AppliedRevision != nil || list[0].AppliedAt != nil || list[0].LastRevision != 9 {
		t.Fatalf("before any report: %+v", list[0])
	}
	ok, err := repo.Applied(ctx, dp.ID, "10.0.0.5:4431", Applied{Serving: 8, Refused: 9, Error: "bad route"})
	if err != nil || !ok {
		t.Fatalf("applied: %v %v", ok, err)
	}
	list, _ = repo.List(ctx, env)
	got := list[0]
	if got.AppliedRevision == nil || *got.AppliedRevision != 8 || got.AppliedAt == nil ||
		got.RefusedRevision != 9 || got.ApplyError != "bad route" || got.LastRevision != 9 {
		t.Fatalf("after a refusal: %+v", got)
	}
	_, _ = repo.Applied(ctx, dp.ID, "10.0.0.5:4431", Applied{Serving: 10})
	again, _ := repo.BySerial(ctx, "01")
	if *again.AppliedRevision != 10 || again.RefusedRevision != 0 || again.ApplyError != "" ||
		again.ApplyErrors == nil || len(again.ApplyErrors) != 0 {
		t.Fatalf("after serving: %+v", again)
	}
	// served with errors, then without
	broken := []string{"route r1: script: timeout_ms must be at least 1", "consumer ann: bad key"}
	_, _ = repo.Applied(ctx, dp.ID, "10.0.0.5:4431", Applied{Serving: 11, Errors: broken})
	if v, _ := repo.BySerial(ctx, "01"); !slices.Equal(v.ApplyErrors, broken) || *v.AppliedRevision != 11 {
		t.Fatalf("with errors: %+v", v)
	}
	_, _ = repo.Applied(ctx, dp.ID, "10.0.0.5:4431", Applied{Serving: 12})
	if v, _ := repo.BySerial(ctx, "01"); len(v.ApplyErrors) != 0 {
		t.Fatalf("errors kept: %+v", v)
	}
	_, _ = repo.Applied(ctx, dp.ID, "10.0.0.5:4431", Applied{Serving: 13, Errors: broken})
	_ = repo.Opened(ctx, dp.ID, Contact{Stream: "s9", Revision: 13, Addr: "10.0.0.6:1"})
	if v, _ := repo.BySerial(ctx, "01"); len(v.ApplyErrors) != 0 {
		t.Fatalf("a new stream keeps the errors: %+v", v)
	}
}

// A new stream starts unconfirmed: what the previous process served and
// refused is not shown as the new one's, heartbeats keep what the new
// one reports, and a late report of the previous stream is ignored.
func TestANewStreamStartsUnconfirmed(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewDataPlaneRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "prod")
	dp, _ := repo.Register(ctx, env, "plane-1", "01", time.Now().Add(time.Hour))
	_ = repo.Opened(ctx, dp.ID, Contact{Stream: "s1", Revision: 78, Addr: "10.0.0.1:1000", Hostname: "first"})
	_, _ = repo.Applied(ctx, dp.ID, "10.0.0.1:1000", Applied{Serving: 77, Refused: 78, Error: "bad config"})

	_ = repo.Opened(ctx, dp.ID, Contact{Stream: "s2", Revision: 79, Addr: "10.0.0.2:2000", Hostname: "replacement"})
	v, _ := repo.BySerial(ctx, "01")
	if v.AppliedRevision != nil || v.AppliedAt != nil || v.RefusedRevision != 0 || v.ApplyError != "" ||
		v.Hostname != "replacement" || v.LastRevision != 79 {
		t.Fatalf("new stream: %+v", v)
	}
	if ok, _ := repo.Applied(ctx, dp.ID, "10.0.0.1:1000", Applied{Serving: 77, Refused: 78, Error: "bad config"}); ok {
		t.Fatal("a report of the previous stream was taken")
	}
	if ok, _ := repo.Applied(ctx, dp.ID, "10.0.0.2:2000", Applied{Serving: 79}); !ok {
		t.Fatal("the new stream's report was not taken")
	}
	_ = repo.Seen(ctx, dp.ID, Contact{Stream: "s2", Revision: 79, Addr: "10.0.0.2:2000", Hostname: "replacement"})
	v, _ = repo.BySerial(ctx, "01")
	if v.AppliedRevision == nil || *v.AppliedRevision != 79 || v.RefusedRevision != 0 {
		t.Fatalf("after a heartbeat: %+v", v)
	}
}

// Two streams overlap (the previous one not yet gone): the older one's
// heartbeat does not overwrite the current stream's contact, and the
// current one's heartbeat keeps its confirmation.
func TestAnOlderStreamsHeartbeatIsIgnored(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewDataPlaneRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "prod")
	dp, _ := repo.Register(ctx, env, "plane-1", "01", time.Now().Add(time.Hour))
	a := Contact{Stream: "a", Revision: 78, Addr: "10.0.0.1:1000", Hostname: "old", Version: "0.1.0"}
	b := Contact{Stream: "b", Revision: 80, Addr: "10.0.0.2:2000", Hostname: "new", Version: "0.2.0"}
	if err := repo.Opened(ctx, dp.ID, a); err != nil {
		t.Fatal(err)
	}
	if err := repo.Opened(ctx, dp.ID, b); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.Applied(ctx, dp.ID, b.Addr, Applied{Serving: 80}); err != nil || !ok {
		t.Fatalf("current report: accepted=%v err=%v", ok, err)
	}
	checkCurrent := func(phase string) time.Time {
		t.Helper()
		v, err := repo.BySerial(ctx, "01")
		if err != nil || v == nil || v.LastSeenAt == nil {
			t.Fatalf("%s: contact=%+v err=%v", phase, v, err)
		}
		if v.Hostname != b.Hostname || v.LastAddr != b.Addr || v.Version != b.Version ||
			v.LastRevision != b.Revision || v.AppliedRevision == nil || *v.AppliedRevision != 80 {
			t.Fatalf("%s: got host %s sent %d", phase, v.Hostname, v.LastRevision)
		}
		return *v.LastSeenAt
	}
	before := checkCurrent("before stale heartbeat")
	if err := repo.Seen(ctx, dp.ID, a); err != nil {
		t.Fatal(err)
	}
	if after := checkCurrent("after stale heartbeat"); !after.Equal(before) {
		t.Fatalf("stale heartbeat changed last_seen_at from %s to %s", before, after)
	}
	if err := repo.Seen(ctx, dp.ID, b); err != nil {
		t.Fatal(err)
	}
	checkCurrent("after current heartbeat")
}

// Of some serials, those with no active certificate: revoked, or gone
// (with their environment), in one query.
func TestInactiveSerialsAreFoundAtOnce(t *testing.T) {
	pool, _ := testPool(t)
	repo := NewDataPlaneRepository(pool)
	ctx := context.Background()
	env := newEnv(t, pool, "production")
	exp := time.Now().Add(time.Hour)
	for name, serial := range map[string]string{"edge-1": "a1", "edge-2": "a2"} {
		if _, err := repo.Register(ctx, env, name, serial, exp); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.Revoke(ctx, env, "edge-2"); err != nil {
		t.Fatal(err)
	}
	got, err := repo.InactiveSerials(ctx, []string{"a1", "a2", "gone"})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"a2", "gone"}) {
		t.Fatalf("inactive %v, want [a2 gone]", got)
	}
	if got, err := repo.InactiveSerials(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("of none: %v %v", got, err)
	}
}
