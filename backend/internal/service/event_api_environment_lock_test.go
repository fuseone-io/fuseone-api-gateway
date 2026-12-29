// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/fuseone/api-gateway/internal/repository"
)

// Arrange a specific overlap using the database's wait graph. Poll from
// a separate connection so the transaction holding the gate can commit.
// A second waiter may queue behind the first at the tuple lock.
func (f eventEnvFixture) waitForWaiter(t *testing.T, ctx context.Context, blocker, first int32) int32 {
	t.Helper()
	for {
		var pid int32
		err := f.pool.QueryRow(ctx, `SELECT pid FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> $2
			AND pg_blocking_pids(pid) && ARRAY[$1::int, $2::int] LIMIT 1`, blocker, first).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f eventEnvFixture) holdAPI(t *testing.T, ctx context.Context, id uuid.UUID) pgx.Tx {
	t.Helper()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := f.repo.LockForDeployment(ctx, tx, id); err != nil {
		t.Fatal(err)
	}
	return tx
}

// Stop publication after it has the revision, while it locks the API.
// Environment deletion must wait without taking the row the new route needs.
func TestEventAPIPublicationAndEnvironmentDelete(t *testing.T) {
	for _, existing := range []bool{true, false} {
		name := "redeploy"
		if !existing {
			name = "no current deployment"
		}
		t.Run(name, func(t *testing.T) {
			f := newEventEnvFixture(t)
			f.deploy(t, f.src)
			if !existing {
				if err := f.deployer.Undeploy(f.ctx, f.api.ID, f.src); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
			defer cancel()
			gate := f.holdAPI(t, ctx, f.api.ID)
			publish, remove := make(chan error, 1), make(chan error, 1)
			go func() {
				_, err := f.deployer.Deploy(ctx, f.api.ID, f.src, &f.user)
				publish <- err
			}()
			publisher := f.waitForWaiter(t, ctx, int32(gate.Conn().PgConn().PID()), 0)
			go func() { remove <- repository.NewEnvironmentRepository(f.pool).Delete(ctx, f.src) }()
			f.waitForWaiter(t, ctx, publisher, 0)
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if pe, de := <-publish, <-remove; pe != nil || de != nil {
				t.Fatalf("publication: %v, delete: %v", pe, de)
			}
			if f.status(t) != "draft" || len(f.routes(t, f.src)) != 0 {
				t.Fatal("deployment or routes outlived the environment")
			}
		})
	}
}

// A selected environment can disappear after the deployer's first read.
func TestEventAPIPublishToDisappearingEnvironment(t *testing.T) {
	f := newEventEnvFixture(t)
	f.deploy(t, f.src)
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	if _, err = tx.Exec(f.ctx, `DELETE FROM environments WHERE id=$1`, f.src); err != nil {
		t.Fatal(err)
	}
	err = f.commitDuring(t, tx, func(ctx context.Context) error {
		_, err := f.deployer.Deploy(ctx, f.api.ID, f.src, &f.user)
		return err
	})
	if !errors.Is(err, ErrEnvironmentNotFound) {
		t.Fatalf("wanted ENVIRONMENT_NOT_FOUND, got %v", err)
	}
}

// Both environments contain the same APIs in opposite deployment order.
// Hold the first API by ID until both deletions are waiting for it.
func TestEventAPIEnvironmentDeletesInOppositeOrder(t *testing.T) {
	f := newEventEnvFixture(t)
	a, b := *f.api, *f.api
	b.Name, b.Slug, b.TopicName = "Users", "users", "users"
	if err := f.repo.Create(f.ctx, &b); err != nil {
		t.Fatal(err)
	}
	if a.ID.String() > b.ID.String() {
		a, b = b, a
	}
	f.api = &a
	f.deploy(t, f.src)
	f.api = &b
	f.deploy(t, f.src)
	f.deploy(t, f.dst)
	f.api = &a
	f.deploy(t, f.dst)
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	envs := repository.NewEnvironmentRepository(f.pool)
	gate := f.holdAPI(t, ctx, a.ID)
	blocker := int32(gate.Conn().PgConn().PID())
	results := make(chan error, 2)
	go func() { results <- envs.Delete(ctx, f.src) }()
	first := f.waitForWaiter(t, ctx, blocker, 0)
	go func() { results <- envs.Delete(ctx, f.dst) }()
	f.waitForWaiter(t, ctx, blocker, first)
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if one, two := <-results, <-results; one != nil || two != nil {
		t.Fatalf("deletions: %v, %v", one, two)
	}
	for _, id := range []uuid.UUID{a.ID, b.ID} {
		api, err := f.repo.GetByID(ctx, id)
		if err != nil || api == nil || api.Status != "draft" || len(api.Deployments) != 0 {
			t.Fatalf("API %+v, error %v", api, err)
		}
	}
}

// The environment becoming the default while a delete waits must survive.
func TestEventAPIDeleteWaitsForDefaultSwitch(t *testing.T) {
	f := newEventEnvFixture(t)
	f.deploy(t, f.src)
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	if _, err = tx.Exec(f.ctx, `UPDATE environments SET is_default = false WHERE is_default`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(f.ctx, `UPDATE environments SET is_default = true WHERE id = $1`, f.src); err != nil {
		t.Fatal(err)
	}
	envs := repository.NewEnvironmentRepository(f.pool)
	err = f.commitDuring(t, tx, func(ctx context.Context) error { return envs.Delete(ctx, f.src) })
	if err == nil {
		t.Fatal("deleted the new default environment")
	}
	env, err := envs.GetDefault(f.ctx)
	if err != nil || env == nil || env.ID != f.src || f.status(t) != "active" {
		t.Fatalf("lost the default or its deployment: %+v, %v", env, err)
	}
}

// An older update could save an empty slug. Its row must remain deletable.
func TestEventAPIDeletesLegacyEmptySlug(t *testing.T) {
	f := newEventEnvFixture(t)
	if _, err := f.pool.Exec(f.ctx, `UPDATE event_apis SET slug='' WHERE id=$1`, f.api.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.deployer.Delete(f.ctx, f.api.ID); err != nil {
		t.Fatalf("deleting a stored API with empty slug: %v", err)
	}
	if api, err := f.repo.GetByID(f.ctx, f.api.ID); err != nil || api != nil {
		t.Fatalf("API still present: %+v (%v)", api, err)
	}
}
