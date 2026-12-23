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

func TestAChangeInPostgresReachesTheSubscribers(t *testing.T) {
	pool, dsn := testdb.Pool(t)
	repo := repository.NewGatewayConfigRepository(pool)
	env := testdb.Env(t, pool, "production")
	hub := NewHub(repo)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ready := make(chan struct{})
	go Listen(ctx, dsn, hub, time.Hour, zap.NewNop(), ready)
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("listener not ready")
	}

	sub, first, err := hub.Subscribe(ctx, env, "s1")
	if err != nil || first.Revision != 0 {
		t.Fatalf("subscribe: %d %v", first.Revision, err)
	}
	defer hub.Unsubscribe(sub)

	if _, err := repo.Put(ctx, env, "routes", "1", json.RawMessage(`{"id":"1","uri":"/a"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case snap := <-sub.Updates():
		if snap.Revision != 1 {
			t.Fatalf("revision %d", snap.Revision)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the change did not arrive")
	}
}

func TestARevocationEndsTheSubscription(t *testing.T) {
	pool, dsn := testdb.Pool(t)
	dps := repository.NewDataPlaneRepository(pool)
	env := testdb.Env(t, pool, "production")
	hub := NewHub(repository.NewGatewayConfigRepository(pool))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	go Listen(ctx, dsn, hub, time.Hour, zap.NewNop(), ready)
	<-ready

	_, _ = dps.Register(ctx, env, "edge-1", "0b", time.Now().Add(time.Hour))
	sub, _, _ := hub.Subscribe(ctx, env, "0b")
	defer hub.Unsubscribe(sub)
	if _, err := dps.Revoke(ctx, env, "edge-1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sub.Kicked():
	case <-time.After(5 * time.Second):
		t.Fatal("the revoked data plane kept its stream")
	}
}
