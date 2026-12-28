// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func waitFor[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

// The resync runs on every subscription, so what changed while the
// listener was reconnecting is reloaded.
func TestListenAndResyncAfterReconnect(t *testing.T) {
	pool := testPool(t)
	channel := fmt.Sprintf("eg_test_%d", time.Now().UnixNano())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	synced := make(chan struct{}, 4)
	got := make(chan string, 4)
	l := NewPGListener(pool, zap.NewNop())
	go l.ListenAndResync(ctx, channel, func() { synced <- struct{}{} }, func(p string) { got <- p })

	waitFor(t, synced, "first resync")
	if _, err := pool.Exec(ctx, "SELECT pg_notify($1, 'one')", channel); err != nil {
		t.Fatal(err)
	}
	if p := waitFor(t, got, "notification"); p != "one" {
		t.Fatalf("payload %q", p)
	}

	// Drop the listening connection.
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE query = 'LISTEN ' || $1`,
		channel).Scan(&n); err != nil || n != 1 {
		t.Fatalf("terminated %d listeners: %v", n, err)
	}
	waitFor(t, synced, "resync after reconnect")
	if _, err := pool.Exec(ctx, "SELECT pg_notify($1, 'two')", channel); err != nil {
		t.Fatal(err)
	}
	if p := waitFor(t, got, "notification after reconnect"); p != "two" {
		t.Fatalf("payload %q", p)
	}
}
