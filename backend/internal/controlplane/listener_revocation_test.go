// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// The hub survives a listener reconnect. Model a revocation committed before
// LISTEN resumes, without depending on the timing of the reconnect backoff.
func TestTheListenerReconcilesAMissedRevocation(t *testing.T) {
	pool, dsn := testdb.Pool(t)
	env := testdb.Env(t, pool, "production")
	dps := repository.NewDataPlaneRepository(pool)
	hub := NewHub(repository.NewGatewayConfigRepository(pool))
	hub.WatchRevocations(dps)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := dps.Register(ctx, env, "edge-1", "0b", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	sub, _, err := hub.Subscribe(ctx, env, "0b")
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Unsubscribe(sub)
	serials, err := dps.Revoke(ctx, env, "edge-1")
	if err != nil || len(serials) != 1 || serials[0] != "0b" {
		t.Fatalf("revoking edge-1: serials %v, err %v", serials, err)
	}
	ready, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		Listen(ctx, dsn, hub, 100*time.Millisecond, zap.NewNop(), ready)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("listener did not stop")
		}
	}()
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("listener not ready")
	}
	select {
	case <-sub.Kicked():
	case <-time.After(800 * time.Millisecond):
		t.Fatal("subscription was not reconciled on listener startup or subsequent reloads")
	}
}
