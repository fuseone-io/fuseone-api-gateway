// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// Reconciliation alone does not prove that a new session has LISTENed.
func TestTheListenerOpensANewSessionAfterADisconnect(t *testing.T) {
	pool, dsn := testdb.Pool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var calls atomic.Int32
	events := make(follower, 1)
	follow := map[string]func(context.Context){"analytics_backend": func(ctx context.Context) {
		calls.Add(1)
		// Bound the rate if a broken connection is retried without a wait.
		time.Sleep(10 * time.Millisecond)
		events.reconcile(ctx)
	}}
	startFollowing(t, dsn, follow, time.Hour)
	events.wait(t, time.Second, "at startup")
	pid := func() int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `SELECT coalesce(max(pid),0) FROM pg_stat_activity WHERE application_name=$1 AND datname=current_database()`, settingsListenerName).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := pid()
	if first == 0 {
		t.Fatal("missing original listener")
	}
	var killed bool
	if err := pool.QueryRow(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid=$1 AND application_name=$2 AND datname=current_database()`, first, settingsListenerName).Scan(&killed); err != nil || !killed {
		t.Fatalf("terminate test listener: %v", err)
	}
	until := time.Now().Add(4 * time.Second)
	for {
		if current := pid(); current != 0 && current != first {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("no new Postgres session, %d reconciliation calls after disconnect", calls.Load()-1)
		}
		time.Sleep(50 * time.Millisecond)
	}
	events.wait(t, 2*time.Second, "on a new connection")
	events.none(t, 150*time.Millisecond, "while idle after reconnect")
	if _, err := pool.Exec(ctx, "SELECT pg_notify($1, $2)", repository.SettingsChannel, "analytics_backend"); err != nil {
		t.Fatal(err)
	}
	events.wait(t, time.Second, "on a new notification")
}

// Notifications for unrelated keys cannot postpone the resync indefinitely.
func TestOtherSettingsDoNotPostponeTheReconciliation(t *testing.T) {
	pool, dsn := testdb.Pool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	events := make(follower, 1)
	startFollowing(t, dsn, map[string]func(context.Context){"analytics_backend": events.reconcile}, 250*time.Millisecond)
	events.wait(t, time.Second, "at startup")
	tick := time.NewTicker(30 * time.Millisecond)
	defer tick.Stop()
	timer := time.NewTimer(1200 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-events:
			return
		case <-tick.C:
			if _, err := pool.Exec(ctx, "SELECT pg_notify($1, $2)", repository.SettingsChannel, "general"); err != nil {
				t.Fatal(err)
			}
		case <-timer.C:
			t.Fatal("no analytics resync across more than four periods while other settings changed")
		}
	}
}
