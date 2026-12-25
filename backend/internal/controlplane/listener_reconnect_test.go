// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// A lost connection is listened again on a new session, which gets the
// changes made after.
func TestTheConfigListenerOpensANewSessionAfterADisconnect(t *testing.T) {
	pool, dsn := testdb.Pool(t)
	repo := repository.NewGatewayConfigRepository(pool)
	env := testdb.Env(t, pool, "production")
	hub := NewHub(repo)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	go Listen(ctx, dsn, hub, time.Hour, zap.NewNop(), ready)
	<-ready
	sub, _, err := hub.Subscribe(ctx, env, "s1")
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Unsubscribe(sub)

	pid := func() int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `SELECT coalesce(max(pid), 0) FROM pg_stat_activity
			WHERE application_name = $1 AND datname = current_database()`, listenerName).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := pid()
	if first == 0 {
		t.Fatal("listener session not found")
	}
	if _, err := pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, first); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for current := pid(); current == 0 || current == first; current = pid() {
		if time.Now().After(deadline) {
			t.Fatal("no new listener session after the disconnect")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// drain what the reconnection's reload may have sent
	for drained := false; !drained; {
		select {
		case <-sub.Updates():
		case <-time.After(200 * time.Millisecond):
			drained = true
		}
	}
	if _, err := repo.Put(ctx, env, "routes", "1", json.RawMessage(`{"id":"1","uri":"/a"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case snap := <-sub.Updates():
		if snap.Revision != 1 {
			t.Fatalf("revision %d", snap.Revision)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a change after reconnecting did not arrive")
	}
}

// Notifications of other environments do not postpone the periodic reload:
// a change whose notification is lost is caught up with all the same.
func TestOtherEnvironmentsDoNotPostponeTheReload(t *testing.T) {
	pool, dsn := testdb.Pool(t)
	repo := repository.NewGatewayConfigRepository(pool)
	env := testdb.Env(t, pool, "production")
	other := testdb.Env(t, pool, "staging")
	hub := NewHub(repo)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	go Listen(ctx, dsn, hub, 250*time.Millisecond, zap.NewNop(), ready)
	<-ready
	sub, _, err := hub.Subscribe(ctx, env, "s1")
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Unsubscribe(sub)

	// a change with no notification (one lost)
	if _, err := pool.Exec(ctx, `INSERT INTO gateway_config_revisions (environment_id, revision) VALUES ($1, 1)
		ON CONFLICT (environment_id) DO UPDATE SET revision = 1`, env); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
		VALUES ($1, 'routes', '1', '{"id":"1","uri":"/a"}', 1)`, env); err != nil {
		t.Fatal(err)
	}
	tick := time.NewTicker(30 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(1500 * time.Millisecond)
	for {
		select {
		case snap := <-sub.Updates():
			if snap.Revision == 1 {
				return
			}
		case <-tick.C:
			if _, err := pool.Exec(ctx, `SELECT pg_notify($1, $2)`, repository.ConfigChannel, other.String()); err != nil {
				t.Fatal(err)
			}
		case <-timeout:
			t.Fatal("not reloaded in six periods while other environments changed")
		}
	}
}
