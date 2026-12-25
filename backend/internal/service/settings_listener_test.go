// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// follower counts the reconciliations of one setting.
type follower chan struct{}

func (f follower) reconcile(context.Context) {
	select {
	case f <- struct{}{}:
	default:
	}
}

func (f follower) wait(t *testing.T, within time.Duration, why string) {
	t.Helper()
	select {
	case <-f:
	case <-time.After(within):
		t.Fatalf("no reconciliation %s", why)
	}
}

func (f follower) none(t *testing.T, within time.Duration, why string) {
	t.Helper()
	select {
	case <-f:
		t.Fatalf("a reconciliation %s", why)
	case <-time.After(within):
	}
}

func startFollowing(t *testing.T, dsn string, follow map[string]func(context.Context), resync time.Duration) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ready := make(chan struct{})
	go FollowSettings(ctx, dsn, follow, resync, zap.NewNop(), ready)
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("not listening")
	}
}

func TestASettingWrittenIsReconciled(t *testing.T) {
	ctx := context.Background()
	pool, dsn := testdb.Pool(t)
	var user uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	repo := repository.NewSettingsRepository(pool)
	followed, other := make(follower, 1), make(follower, 1)
	startFollowing(t, dsn, map[string]func(context.Context){"followed": followed.reconcile, "other": other.reconcile}, time.Hour)
	// once listening, each is read
	followed.wait(t, time.Second, "once listening")
	other.wait(t, time.Second, "once listening")

	if err := repo.Upsert(ctx, "followed", json.RawMessage(`{}`), user); err != nil {
		t.Fatal(err)
	}
	followed.wait(t, 2*time.Second, "after a write")
	other.none(t, 300*time.Millisecond, "of a setting not written")
	// one not followed changes nothing
	if err := repo.Upsert(ctx, "unfollowed", json.RawMessage(`{}`), user); err != nil {
		t.Fatal(err)
	}
	followed.none(t, 300*time.Millisecond, "for a setting not followed")
}

// A notification lost (here: a write that sends none) is caught up with
// at the next periodic reconciliation.
func TestALostNotificationIsCaughtUp(t *testing.T) {
	_, dsn := testdb.Pool(t)
	followed := make(follower, 1)
	startFollowing(t, dsn, map[string]func(context.Context){"followed": followed.reconcile}, 300*time.Millisecond)
	followed.wait(t, time.Second, "once listening")
	followed.wait(t, 2*time.Second, "periodically")
}

// After the connection is lost, it is listened again, and read again.
func TestTheListenerReconnects(t *testing.T) {
	ctx := context.Background()
	pool, dsn := testdb.Pool(t)
	var user uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	followed := make(follower, 1)
	startFollowing(t, dsn, map[string]func(context.Context){"followed": followed.reconcile}, time.Hour)
	followed.wait(t, time.Second, "once listening")

	var ended int
	if err := pool.QueryRow(ctx, `SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
		WHERE application_name = $1 AND datname = current_database()`, settingsListenerName).Scan(&ended); err != nil || ended == 0 {
		t.Fatalf("listener connection not found: %d %v", ended, err)
	}
	followed.wait(t, 5*time.Second, "after reconnecting")
	if err := repository.NewSettingsRepository(pool).Upsert(ctx, "followed", json.RawMessage(`{}`), user); err != nil {
		t.Fatal(err)
	}
	followed.wait(t, 2*time.Second, "after a write, reconnected")
}
