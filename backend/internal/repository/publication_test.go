// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"testing"
	"time"
)

// A batch inside a publication joins it. On a transaction of its own it
// waited for the revision lock the publication holds, forever.
func TestBatchJoinsThePublication(t *testing.T) {
	pool, _ := testPool(t)
	env := newEnv(t, pool, "pub")
	store := NewGatewayConfigRepository(pool)
	deps := NewApiDeploymentRepository(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := deps.Publish(ctx, env, func(ctx context.Context) error {
		_, err := store.Batch(ctx, env, func(BatchReader) ([]Write, error) {
			return []Write{{Kind: "routes", ID: "1", Value: raw(`{"id":"1","uri":"/a"}`)}}, nil
		})
		return err
	})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if _, found, err := store.Get(context.Background(), env, "routes", "1"); err != nil || !found {
		t.Fatalf("route after the publication: %v %v", found, err)
	}
	if rev, err := store.Revision(context.Background(), env); err != nil || rev != 1 {
		t.Fatalf("revision %d %v", rev, err)
	}
}
