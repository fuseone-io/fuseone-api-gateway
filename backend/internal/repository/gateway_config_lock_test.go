// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Pause the real recorder after it has locked the revision. No extra locks
// are taken. The environment deletion runs through the production repository.
type pauseAfterRevision struct {
	locked chan uint32
	resume chan struct{}
	once   sync.Once
}

type revisionQueryKey struct{}

func (p *pauseAfterRevision) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.Contains(q.SQL, "gateway_config_revisions") && strings.Contains(q.SQL, "FOR UPDATE") {
		return context.WithValue(ctx, revisionQueryKey{}, true)
	}
	return ctx
}

func (p *pauseAfterRevision) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, q pgx.TraceQueryEndData) {
	if q.Err != nil || ctx.Value(revisionQueryKey{}) == nil {
		return
	}
	p.once.Do(func() {
		p.locked <- conn.PgConn().PID()
		select {
		case <-p.resume:
		case <-ctx.Done():
		}
	})
}

func TestRecordAPISIXConcurrentEnvironmentDelete(t *testing.T) {
	for _, op := range []string{"put", "delete"} {
		t.Run(op, func(t *testing.T) {
			pool, _ := testPool(t)
			env := newEnv(t, pool, "disposable")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := pool.Exec(ctx, "UPDATE environments SET engine='apisix' WHERE id=$1", env); err != nil {
				t.Fatal(err)
			}
			if _, err := NewGatewayConfigRepository(pool).Put(ctx, env, "routes", "r", raw(`{"uri":"/old"}`)); err != nil {
				t.Fatal(err)
			}

			pause := &pauseAfterRevision{locked: make(chan uint32, 1), resume: make(chan struct{})}
			cfg := pool.Config()
			cfg.ConnConfig.Tracer = pause
			writer, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			resume := sync.OnceFunc(func() { close(pause.resume) })
			defer resume()
			repo := NewGatewayConfigRepository(writer)
			recorded := make(chan error, 1)
			go func() {
				var err error
				if op == "put" {
					_, err = repo.RecordAPISIXPut(ctx, env, "routes", "r", raw(`{"uri":"/new"}`))
				} else {
					_, err = repo.RecordAPISIXDelete(ctx, env, "routes", "r")
				}
				recorded <- err
			}()
			var pid uint32
			select {
			case pid = <-pause.locked:
			case err := <-recorded:
				t.Fatalf("recorder exited before revision lock: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			deleted := make(chan error, 1)
			go func() { deleted <- NewEnvironmentRepository(pool).Delete(ctx, env) }()
			for {
				var blocked bool
				err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
                    WHERE datname=current_database() AND query LIKE 'DELETE FROM environments%'
                    AND $1::int=ANY(pg_blocking_pids(pid)))`, int(pid)).Scan(&blocked)
				if err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case err := <-deleted:
					t.Fatalf("environment delete finished early: %v", err)
				case <-time.After(5 * time.Millisecond):
				}
			}
			resume()
			recordErr, deleteErr := <-recorded, <-deleted
			if recordErr != nil || deleteErr != nil {
				t.Fatalf("record %s: %v, delete environment: %v", op, recordErr, deleteErr)
			}
		})
	}
}

func TestRecordAPISIXAfterEnvironmentDelete(t *testing.T) {
	pool, _ := testPool(t)
	env := newEnv(t, pool, "removed")
	ctx := context.Background()
	if err := NewEnvironmentRepository(pool).Delete(ctx, env); err != nil {
		t.Fatal(err)
	}
	repo := NewGatewayConfigRepository(pool)
	if ok, err := repo.RecordAPISIXPut(ctx, env, "routes", "r", raw(`{"uri":"/r"}`)); ok || err != nil {
		t.Errorf("late put: recorded=%v, err=%v", ok, err)
	}
	if ok, err := repo.RecordAPISIXDelete(ctx, env, "routes", "r"); ok || err != nil {
		t.Errorf("late delete: recorded=%v, err=%v", ok, err)
	}
}
