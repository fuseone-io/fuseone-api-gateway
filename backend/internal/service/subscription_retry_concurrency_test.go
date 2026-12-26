// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
)

// A second replica read the pending list but has not acquired the lock yet.
type beforeReleaseLock struct{ run func() }

func (b *beforeReleaseLock) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if b.run != nil && strings.Contains(q.SQL, "pg_advisory_lock") {
		run := b.run
		b.run = nil
		run()
	}
	return ctx
}

func (b *beforeReleaseLock) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestSubscriptionStaleRetryDoesNotClearManualGroup(t *testing.T) {
	s := newSubSetup(t)
	sub := s.approve(t, s.api(t, s.prod), "gold")
	suspendWithReleasePending(t, s, sub, s.prod)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	hook := &beforeReleaseLock{run: func() {
		if err := s.svc.RetryReleases(ctx); err != nil {
			t.Fatal(err)
		}
		if got := s.prd.group("alice"); got != nil {
			t.Fatalf("first worker did not remove group: %v", got)
		}
		if envs, err := s.subs.GrantedEnvironments(ctx, sub.ID); err != nil || len(envs) > 0 {
			t.Fatalf("grant not cleared: %v %v", envs, err)
		}
		// A local operator assigns the same plan after the release completed.
		s.prd.mu.Lock()
		s.prd.consumers["alice"]["group_id"] = "gold"
		s.prd.mu.Unlock()
	}}
	cfg := s.pool.Config()
	cfg.ConnConfig.Tracer = hook
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	replica := NewSubscriptionService(repository.NewSubscriptionRepository(pool), s.deploys, s.svc.envs, s.svc.clients, zap.NewNop())
	if err := replica.RetryReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if hook.run != nil {
		t.Fatal("the second replica did not reach the lock")
	}
	if got := s.prd.group("alice"); got != "gold" {
		t.Fatalf("stale retry removed a manually assigned group: %v", got)
	}
}

// One replica holds the lock while a burst of revocations arrives at
// another replica. The latter uses the default application pool size.
func TestSubscriptionReleaseProgressWithBusyPool(t *testing.T) {
	s := newSubSetup(t)
	const workers = 10
	ids := make([]uuid.UUID, workers)
	for i := range ids {
		ids[i] = s.approve(t, s.api(t, s.prod), "gold").ID
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	cfg := s.pool.Config()
	cfg.MaxConns = workers
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	replica := NewSubscriptionService(repository.NewSubscriptionRepository(pool), s.deploys, s.svc.envs, s.svc.clients, zap.NewNop())
	unlock, err := s.subs.LockGrants(ctx, "alice", s.prod)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, workers)
	for _, id := range ids {
		go func(id uuid.UUID) {
			_, err := replica.Revoke(ctx, id, "")
			done <- err
		}(id)
	}
	// Allow up to two seconds for requests to queue. A fixed implementation
	// may limit concurrent lock waiters, so reaching ten is not required.
	until := time.Now().Add(2 * time.Second)
	var queued int
	for time.Now().Before(until) {
		err = s.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
            WHERE datname=current_database() AND wait_event='advisory'`).Scan(&queued)
		if err != nil || queued == workers {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	var failures int
	var last error
	for range ids {
		if err := <-done; err != nil {
			failures++
			last = err
		}
	}
	if failures > 0 || ctx.Err() != nil {
		t.Fatalf("queued=%d failed=%d/%d after external unlock, last error=%v, context=%v", queued, failures, workers, last, ctx.Err())
	}
	if got := s.prd.group("alice"); got != nil {
		t.Fatalf("last release left the plan behind: %v", got)
	}
}
