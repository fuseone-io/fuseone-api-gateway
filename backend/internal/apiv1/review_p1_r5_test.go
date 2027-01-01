// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/testdb"
)

// Reverse of the fourth review's race. The environment removal is already
// in progress when the HTTP request reaches the subscription transaction.
func TestReviewP1R5EnvironmentRemovalFirst(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	api, plan, app := published(t, x, admin, "deleting-first")
	env := testdb.Env(t, x.pool, "deleting")
	x.call("POST", "/apis/"+api+"/adhesion", admin, env.String(),
		map[string]any{"offline_window_seconds": 900, "unlisted_nodes_retired": true}, 200)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := x.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// Hold the uncommitted cascade so the normal environment lookup can
	// still see the row. Commit only after observing the waiter.
	if _, err = tx.Exec(ctx, "DELETE FROM environments WHERE id=$1", env); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		until := time.Now().Add(5 * time.Second)
		for time.Now().Before(until) {
			var blocked bool
			err := x.pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))", int32(tx.Conn().PgConn().PID())).Scan(&blocked)
			if err != nil {
				_ = tx.Rollback(context.Background())
				done <- err
				return
			}
			if blocked {
				done <- tx.Commit(ctx)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		_ = tx.Rollback(context.Background())
		done <- fmt.Errorf("request did not wait for the deletion")
	}()
	result := x.call("POST", "/plan-subscriptions", admin, env.String(), map[string]any{"plan_id": plan, "application_id": app}, 409)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var refused struct{ Error struct{ Code string } }
	if err := json.Unmarshal(result.body, &refused); err != nil {
		t.Fatal(err)
	}
	t.Logf("environment removed while waiting: HTTP %d, code %s", result.status, refused.Error.Code)
	if refused.Error.Code != "INVALID_STATE" {
		t.Fatal("expected INVALID_STATE")
	}
	var n int
	if err := x.pool.QueryRow(ctx, "SELECT count(*) FROM plan_subscriptions WHERE environment_id=$1", env).Scan(&n); err != nil || n != 0 {
		t.Fatalf("subscriptions left %d, error %v", n, err)
	}
}
