// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Commit the first transaction only once the second operation has either
// finished or blocked behind it. A fixed sleep could miss the race.
func (f eventEnvFixture) commitDuring(t *testing.T, tx pgx.Tx, other func(context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- other(ctx) }()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			if commitErr := tx.Commit(ctx); commitErr != nil {
				t.Fatal(commitErr)
			}
			return err
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
			var blocked bool
			if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity
   WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, int32(tx.Conn().PgConn().PID())).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked {
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				return <-done
			}
		}
	}
}

// Deleting an environment cascades to its deployments without taking
// the deployer's lock on the Event API.
func TestEventAPIConcurrentEnvironmentDeletes(t *testing.T) {
	f := newEventEnvFixture(t)
	f.deploy(t, f.src)
	f.deploy(t, f.dst)
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	if _, err := tx.Exec(f.ctx, `DELETE FROM environments WHERE id=$1`, f.src); err != nil {
		t.Fatal(err)
	}
	err = f.commitDuring(t, tx, func(ctx context.Context) error {
		_, err := f.pool.Exec(ctx, `DELETE FROM environments WHERE id=$1`, f.dst)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	api, err := f.repo.GetByID(f.ctx, f.api.ID)
	if err != nil {
		t.Fatal(err)
	}
	if api.Status != "draft" || len(api.Deployments) != 0 {
		t.Fatalf("status %s with %d deployments", api.Status, len(api.Deployments))
	}
}

// A deployment committed while Delete waits for the Event API must
// survive and produce DEPLOYED_MEANWHILE, not a foreign key error.
func TestEventAPIDeleteWaitsForConcurrentDeploy(t *testing.T) {
	f := newEventEnvFixture(t)
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	if _, err := f.repo.LockForDeployment(f.ctx, tx, f.api.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.repo.UpsertDeployment(f.ctx, tx, f.api.ID, f.src, nil, []byte(`{"slug":"orders"}`), &f.user); err != nil {
		t.Fatal(err)
	}
	err = f.commitDuring(t, tx, func(ctx context.Context) error { return f.deployer.Delete(ctx, f.api.ID) })
	if !errors.Is(err, ErrEventApiDeployedMeanwhile) {
		t.Fatalf("want DEPLOYED_MEANWHILE, got %v", err)
	}
	if f.status(t) != "active" {
		t.Fatal("lost the new deployment")
	}
}

// Two deletes of the same Event API: the one that waits finds it gone,
// which is not a deployment made meanwhile.
func TestEventAPIConcurrentDeletes(t *testing.T) {
	f := newEventEnvFixture(t)
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	if _, err := tx.Exec(f.ctx, `DELETE FROM event_apis WHERE id=$1`, f.api.ID); err != nil {
		t.Fatal(err)
	}
	err = f.commitDuring(t, tx, func(ctx context.Context) error { return f.deployer.Delete(ctx, f.api.ID) })
	if !errors.Is(err, ErrEventApiNotFound) {
		t.Fatalf("want ErrEventApiNotFound, got %v", err)
	}
}
