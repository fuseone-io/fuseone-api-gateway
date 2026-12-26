// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A caller handling the refusal of a whole batch must not commit a prefix.
func TestReviewFinal122RefusedBatchIsAtomic(t *testing.T) {
	pool, _ := testPool(t)
	env := newEnv(t, pool, "nested")
	store := NewGatewayConfigRepository(pool)
	deps := NewApiDeploymentRepository(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rejected := false
	publishErr := deps.Publish(ctx, env, func(ctx context.Context) error {
		_, err := store.Batch(ctx, env, func(BatchReader) ([]Write, error) {
			return []Write{
				{Kind: "routes", ID: "first", Value: raw(`{"id":"first","uri":"/first"}`)},
				{Kind: "unknown_kind", ID: "second", Value: raw(`{}`)},
			}, nil
		})
		rejected = err != nil
		return nil
	})
	if !rejected {
		t.Fatalf("batch never refused: %v", publishErr)
	}
	_, found, err := store.Get(ctx, env, "routes", "first")
	if err != nil {
		t.Fatal(err)
	}
	rev, err := store.Revision(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	if found || rev != 0 {
		t.Fatalf("refused batch committed a prefix: route=%v revision=%d publish=%v", found, rev, publishErr)
	}
}

func TestReviewFinal122MixedChangesAbortOrCommitTogether(t *testing.T) {
	pool, _ := testPool(t)
	env := newEnv(t, pool, "changes")
	store := NewGatewayConfigRepository(pool)
	deps := NewApiDeploymentRepository(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, abort := range []bool{true, false} {
		err := deps.Publish(ctx, env, func(ctx context.Context) error {
			if _, err := store.Put(ctx, env, "routes", "temporary", raw(`{"id":"temporary"}`)); err != nil {
				return err
			}
			if _, err := store.Batch(ctx, env, func(r BatchReader) ([]Write, error) {
				if _, ok, err := r.Get("routes", "temporary"); err != nil || !ok {
					t.Fatal("missing own write", err)
				}
				return []Write{{Kind: "routes", ID: "keep", Value: raw(`{"id":"keep","uri":"/ok"}`)}}, nil
			}); err != nil {
				return err
			}
			if _, err := store.Delete(ctx, env, "routes", "temporary"); err != nil {
				return err
			}
			if abort {
				return context.Canceled
			}
			return nil
		})
		if abort && err != context.Canceled || !abort && err != nil {
			t.Fatalf("abort=%v err=%v", abort, err)
		}
		rev, e := store.Revision(ctx, env)
		if e != nil {
			t.Fatal(e)
		}
		rows, e := store.Entries(ctx, env, "routes")
		if e != nil {
			t.Fatal(e)
		}
		if abort && (rev != 0 || len(rows) != 0) || !abort && (rev != 1 || len(rows) != 1 || rows[0].ID != "keep") {
			t.Fatalf("abort=%v rev=%d rows=%v", abort, rev, rows)
		}
	}
}

// Check the conflict path too: both writes are valid and PostgreSQL
// remains usable after ON CONFLICT DO NOTHING. Only the group rolls back.
func TestReviewFinal122GroupConflict(t *testing.T) {
	for _, kind := range []string{"batch", "replace"} {
		t.Run(kind, func(t *testing.T) {
			pool, _ := testPool(t)
			env := newEnv(t, pool, "conflict")
			store := NewGatewayConfigRepository(pool)
			deps := NewApiDeploymentRepository(pool)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := deps.Publish(ctx, env, func(ctx context.Context) error {
				if _, err := store.Put(ctx, env, "routes", "prior", raw(`{"id":"prior","uri":"/prior"}`)); err != nil {
					return err
				}
				plan := func(BatchReader) ([]Write, error) {
					return []Write{
						{Kind: "routes", ID: "extra", Create: true, Value: raw(`{"id":"extra","uri":"/extra"}`)},
						{Kind: "routes", ID: "prior", Create: true, Value: raw(`{"id":"prior","uri":"/other"}`)},
					}, nil
				}
				var err error
				if kind == "batch" {
					_, err = store.Batch(ctx, env, plan)
				} else {
					_, err = store.ReplaceAllWith(ctx, env, nil, plan)
				}
				if !errors.Is(err, ErrExists) {
					t.Fatalf("expected a conflict, got %v", err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			rows, err := store.Entries(ctx, env, "routes")
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].ID != "prior" {
				t.Fatalf("%s conflict left %d routes; expected only prior", kind, len(rows))
			}
		})
	}
}
