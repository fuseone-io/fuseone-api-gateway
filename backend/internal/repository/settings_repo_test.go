// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/testdb"
)

func TestASettingCanBeDeleted(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	var user uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	repo := NewSettingsRepository(pool)
	if err := repo.Upsert(ctx, "deleted_setting", json.RawMessage(`{"a":1}`), user); err != nil {
		t.Fatal(err)
	}
	if err := repo.Delete(ctx, "deleted_setting"); err != nil {
		t.Fatal(err)
	}
	if raw, err := repo.Get(ctx, "deleted_setting"); err != nil || raw != nil {
		t.Errorf("after delete: %s, %v", raw, err)
	}
	// deleting what is not there is no error
	if err := repo.Delete(ctx, "deleted_setting"); err != nil {
		t.Error(err)
	}
}
