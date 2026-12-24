// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Counts SQL statements rather than inferring absence of reads from a nil JSON.
// A barrier before the SELECT of resources lets a different pool commit a write.
type reviewQueries struct {
	revisions, resources atomic.Int64
	pause                atomic.Bool
	entered, resume      chan struct{}
}

func (q *reviewQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	sql := strings.ToLower(d.SQL)
	if strings.Contains(sql, "gateway_config_revisions") {
		q.revisions.Add(1)
	}
	if strings.Contains(sql, "gateway_resources") {
		q.resources.Add(1)
		if q.pause.CompareAndSwap(true, false) {
			close(q.entered)
			select {
			case <-q.resume:
			case <-ctx.Done():
			}
		}
	}
	return ctx
}
func (*reviewQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func reviewReader(t *testing.T, dsn string) (*repository.GatewayConfigRepository, *reviewQueries) {
	t.Helper()
	q := &reviewQueries{entered: make(chan struct{}), resume: make(chan struct{})}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = q
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return repository.NewGatewayConfigRepository(pool), q
}

func (q *reviewQueries) wait(t *testing.T) {
	t.Helper()
	select {
	case <-q.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot did not reach the resource query")
	}
}

func reviewRoute(t *testing.T, ctx context.Context, w *repository.GatewayConfigRepository, e uuid.UUID, n int64) {
	t.Helper()
	rev, err := w.Put(ctx, e, "routes", "r", json.RawMessage(fmt.Sprintf(`{"id":"r","uri":"/v%d"}`, n)))
	if err != nil || rev != n {
		t.Fatalf("put revision %d, got %d: %v", n, rev, err)
	}
}

func reviewSnap(t *testing.T, snap repository.ConfigSnapshot, want int64) {
	t.Helper()
	var doc struct{ Routes []struct{ URI string } }
	if err := json.Unmarshal(snap.JSON, &doc); err != nil || snap.Revision != want || len(doc.Routes) != 1 || doc.Routes[0].URI != fmt.Sprintf("/v%d", want) {
		t.Fatalf("want revision %d with its own route, got revision %d routes %v: %v", want, snap.Revision, doc.Routes, err)
	}
}

func reviewQuiet(t *testing.T, s *Sub) {
	t.Helper()
	select {
	case x := <-s.Updates():
		t.Fatalf("unexpected extra update %d", x.Revision)
	default:
	}
}

func TestUnchangedChecksQueryOnlyTheRevision(t *testing.T) {
	p, dsn := testdb.Pool(t)
	env := testdb.Env(t, p, "review")
	r, q := reviewReader(t, dsn)
	w := repository.NewGatewayConfigRepository(p)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var warnings atomic.Int64
	hub := NewHub(Opened(r, sealing.New("test"), func(string) { warnings.Add(1) }))
	reviewRoute(t, ctx, w, env, 1)
	subs := make([]*Sub, 0, 101)
	for i := 0; i < 100; i++ {
		s, first, err := hub.Subscribe(ctx, env, fmt.Sprintf("dp-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		defer hub.Unsubscribe(s)
		reviewSnap(t, first, 1)
		subs = append(subs, s)
	}
	if q.revisions.Load() != 2 || q.resources.Load() != 1 {
		t.Fatalf("initial reads: revisions=%d resources=%d", q.revisions.Load(), q.resources.Load())
	}
	for i := 0; i < 20; i++ {
		hub.RefreshAll(ctx)
		if err := hub.Changed(ctx, env); err != nil {
			t.Fatal(err)
		}
	}
	if q.revisions.Load() != 42 || q.resources.Load() != 1 {
		t.Fatalf("unchanged reads: revisions=%d resources=%d", q.revisions.Load(), q.resources.Load())
	}
	for _, s := range subs {
		reviewQuiet(t, s)
	}
	reviewRoute(t, ctx, w, env, 2)
	q.pause.Store(true)
	done := make(chan error, 1)
	go func() { done <- hub.Changed(ctx, env) }()
	q.wait(t)
	late, first, err := hub.Subscribe(ctx, env, "late")
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Unsubscribe(late)
	reviewSnap(t, first, 1)
	subs = append(subs, late)
	// This commit happens between the revision and resource reads of v2.
	reviewRoute(t, ctx, w, env, 3)
	close(q.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, s := range subs {
		reviewSnap(t, next(t, s), 2)
		reviewQuiet(t, s)
	}
	if q.resources.Load() != 2 {
		t.Fatalf("resource reads at v2: %d", q.resources.Load())
	}
	// The v3 notification was missed. Reconciliation must send exactly v3.
	hub.RefreshAll(ctx)
	hub.RefreshAll(ctx)
	for _, s := range subs {
		reviewSnap(t, next(t, s), 3)
		reviewQuiet(t, s)
	}
	if q.resources.Load() != 3 || q.revisions.Load() != 45 || warnings.Load() != 0 {
		t.Fatalf("reads: revisions=%d resources=%d warnings=%d", q.revisions.Load(), q.resources.Load(), warnings.Load())
	}
	t.Logf("100 subscribers; unchanged: 40 revision SELECTs, 0 resource SELECTs; revision 2 and recovery to 3 each reached 101 with 1 resource SELECT")
}

func TestAnOldReadFinishingLateDoesNotGoBack(t *testing.T) {
	p, dsn := testdb.Pool(t)
	env := testdb.Env(t, p, "order")
	r, q := reviewReader(t, dsn)
	w := repository.NewGatewayConfigRepository(p)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	hub := NewHub(r)
	s, zero, err := hub.Subscribe(ctx, env, "a")
	if err != nil || zero.Revision != 0 || !json.Valid(zero.JSON) {
		t.Fatalf("bad initial snapshot: %v", err)
	}
	defer hub.Unsubscribe(s)
	reviewRoute(t, ctx, w, env, 1)
	q.pause.Store(true)
	done := make(chan error, 1)
	go func() { done <- hub.Changed(ctx, env) }()
	q.wait(t)
	reviewRoute(t, ctx, w, env, 2)
	hub.RefreshAll(ctx)
	reviewSnap(t, next(t, s), 2)
	close(q.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	reviewQuiet(t, s)
	late, first, err := hub.Subscribe(ctx, env, "late")
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Unsubscribe(late)
	reviewSnap(t, first, 2)
	reviewRoute(t, ctx, w, env, 3)
	aborted, stop := context.WithCancel(ctx)
	stop()
	if err := hub.Changed(aborted, env); err == nil {
		t.Fatal("read error lost")
	}
	reviewQuiet(t, s)
	hub.RefreshAll(ctx)
	for _, sub := range []*Sub{s, late} {
		reviewSnap(t, next(t, sub), 3)
		reviewQuiet(t, sub)
	}
}

func TestKnownRevisionsOpenNoSealedKeys(t *testing.T) {
	p, dsn := testdb.Pool(t)
	env := testdb.Env(t, p, "opened")
	r, q := reviewReader(t, dsn)
	w := repository.NewGatewayConfigRepository(p)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sealer := sealing.New("test")
	sealed, err := sealer.Seal("test-value")
	if err != nil {
		t.Fatal(err)
	}
	for i, key := range []string{sealed, sealing.Prefix + "bad"} {
		data, err := json.Marshal(map[string]string{"id": fmt.Sprint(i), "key": key})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Put(ctx, env, "ssls", fmt.Sprint(i), data); err != nil {
			t.Fatal(err)
		}
	}
	var warns atomic.Int64
	hub := NewHub(Opened(r, sealer, func(string) { warns.Add(1) }))
	sub, first, err := hub.Subscribe(ctx, env, "a")
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Unsubscribe(sub)
	if first.Revision != 2 || !strings.Contains(string(first.JSON), "test-value") || strings.Contains(string(first.JSON), sealing.Prefix) {
		t.Fatal("initial snapshot not processed")
	}
	for i := 0; i < 10; i++ {
		hub.RefreshAll(ctx)
	}
	if warns.Load() != 1 || q.resources.Load() != 1 {
		t.Fatalf("warnings=%d resources=%d", warns.Load(), q.resources.Load())
	}
	reviewQuiet(t, sub)
	reviewRoute(t, ctx, w, env, 3)
	hub.RefreshAll(ctx)
	reviewSnap(t, next(t, sub), 3)
	if warns.Load() != 2 || q.resources.Load() != 2 {
		t.Fatalf("warnings=%d resources=%d", warns.Load(), q.resources.Load())
	}
	hub.Unsubscribe(sub)
	hub.RefreshAll(ctx)
	if _, _, err := r.SnapshotSince(ctx, env, 99); err != nil {
		t.Fatal(err)
	}
	if q.resources.Load() != 2 {
		t.Fatal("unexpected reconstruction")
	}
	again, fresh, err := hub.Subscribe(ctx, env, "back")
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Unsubscribe(again)
	reviewSnap(t, fresh, 3)
	if q.resources.Load() != 3 || warns.Load() != 3 {
		t.Fatal("first subscription must rebuild after last subscriber left")
	}
}
