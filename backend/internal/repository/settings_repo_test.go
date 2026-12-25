// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/fuseone/api-gateway/internal/testdb"
)

func TestASwapWritesOnlyOverWhatWasRead(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	var user uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	repo := NewSettingsRepository(pool)
	get := func(key string) string {
		raw, err := repo.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	// none stored: written only while still none
	if ok, err := repo.Swap(ctx, "swapped", nil, json.RawMessage(`{"v": 1}`), user); err != nil || !ok {
		t.Fatalf("first swap: %t %v", ok, err)
	}
	if ok, err := repo.Swap(ctx, "swapped", nil, json.RawMessage(`{"v": 2}`), user); err != nil || ok {
		t.Fatalf("a second first write: %t %v", ok, err)
	}
	// over a value: written only while it is the one read
	read := json.RawMessage(get("swapped"))
	if ok, err := repo.Swap(ctx, "swapped", json.RawMessage(`{"v": 0}`), json.RawMessage(`{"v": 3}`), user); err != nil || ok {
		t.Fatalf("over a value not read: %t %v", ok, err)
	}
	if got := get("swapped"); got != `{"v": 1}` {
		t.Fatalf("stored %s", got)
	}
	// the keys dropped go in the same write, and only when it is done
	if err := repo.Upsert(ctx, "old_copy", json.RawMessage(`{"secret": "x"}`), user); err != nil {
		t.Fatal(err)
	}
	if ok, _ := repo.Swap(ctx, "swapped", nil, json.RawMessage(`{"v": 4}`), user, "old_copy"); ok {
		t.Fatal("a refused swap was written")
	}
	if get("old_copy") == "" {
		t.Fatal("a refused swap dropped a key")
	}
	if ok, err := repo.Swap(ctx, "swapped", read, json.RawMessage(`{"v": 5}`), user, "old_copy"); err != nil || !ok {
		t.Fatalf("over the value read: %t %v", ok, err)
	}
	if got := get("swapped"); got != `{"v": 5}` {
		t.Errorf("stored %s", got)
	}
	if got := get("old_copy"); got != "" {
		t.Errorf("dropped key still stored: %s", got)
	}
}

// A setting written is announced, with its key, once committed; a swap
// refused is not.
func TestSettingChangesAreNotified(t *testing.T) {
	ctx := context.Background()
	pool, dsn := testdb.Pool(t)
	var user uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	repo := NewSettingsRepository(pool)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "LISTEN "+SettingsChannel); err != nil {
		t.Fatal(err)
	}
	next := func() string {
		t.Helper()
		wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		n, err := conn.WaitForNotification(wctx)
		if err != nil {
			return ""
		}
		return n.Payload
	}

	if ok, err := repo.Swap(ctx, "notified", nil, json.RawMessage(`{"v": 1}`), user); err != nil || !ok {
		t.Fatalf("swap: %t %v", ok, err)
	}
	if got := next(); got != "notified" {
		t.Fatalf("after a swap: %q", got)
	}
	if ok, _ := repo.Swap(ctx, "notified", nil, json.RawMessage(`{"v": 2}`), user); ok {
		t.Fatal("a second first write")
	}
	if got := next(); got != "" {
		t.Fatalf("a refused swap announced %q", got)
	}
	if err := repo.Upsert(ctx, "upserted", json.RawMessage(`{}`), user); err != nil {
		t.Fatal(err)
	}
	if got := next(); got != "upserted" {
		t.Fatalf("after an upsert: %q", got)
	}
}
