// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

// What an APISIX Admin API wrote is recorded while the environment is on
// APISIX, and not once it is on the FuseOne Gateway (its store serves).
func TestRecordAPISIXWritesOnlyWhileOnAPISIX(t *testing.T) {
	ctx := context.Background()
	pool, _ := testPool(t)
	repo := NewGatewayConfigRepository(pool)
	var env uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM environments WHERE is_default`).Scan(&env); err != nil {
		t.Fatal(err)
	}
	setEngine := func(engine string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE environments SET engine = $2 WHERE id = $1`, env, engine); err != nil {
			t.Fatal(err)
		}
	}
	has := func() bool {
		t.Helper()
		_, found, err := repo.Get(ctx, env, "global_rules", "r1")
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	value := json.RawMessage(`{"id":"r1","plugins":{}}`)

	setEngine("apisix")
	if ok, err := repo.RecordAPISIXPut(ctx, env, "global_rules", "r1", value); err != nil || !ok || !has() {
		t.Fatalf("on APISIX: recorded=%v err=%v", ok, err)
	}
	setEngine("fuseone-gw")
	if ok, err := repo.RecordAPISIXDelete(ctx, env, "global_rules", "r1"); err != nil || ok || !has() {
		t.Fatalf("on the gateway, a stale APISIX removal: recorded=%v err=%v", ok, err)
	}
	if _, err := repo.Delete(ctx, env, "global_rules", "r1"); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.RecordAPISIXPut(ctx, env, "global_rules", "r1", value); err != nil || ok || has() {
		t.Fatalf("on the gateway, a stale APISIX write: recorded=%v err=%v", ok, err)
	}
}
