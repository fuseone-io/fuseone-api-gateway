// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/repository"
)

// A replica with a prepared query may see the schema change between
// backups. A failed lookup must not replace the last good manifest.
func TestBackupAbortsWhenEnvironmentQueryBecomesInvalid(t *testing.T) {
	ctx := context.Background()
	s := newBackupSetup(t)
	cfg := s.pool.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s.svc.SetEnvironments(repository.NewEnvironmentRepository(pool), s.store, adminClients{})
	dir := t.TempDir()
	if err := s.svc.collect(ctx, dir); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "manifest.json")
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "ALTER TABLE environments RENAME COLUMN metrics_url TO old_metrics_url"); err != nil {
		t.Fatal(err)
	}
	if err := s.svc.collect(ctx, dir); err == nil {
		t.Error("backup succeeded after environment query became invalid")
	}
	after, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(before, after) {
		t.Errorf("previous manifest was replaced: %v", err)
	}
}
