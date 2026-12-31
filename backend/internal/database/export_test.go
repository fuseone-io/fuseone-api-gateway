// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database

import (
	"context"
	"io/fs"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// MigrateBefore applies the migrations before version, as RunMigrations
// does: a database left at an earlier release.
func MigrateBefore(ctx context.Context, pool *pgxpool.Pool, version string) error {
	return migrate(ctx, pool, zap.NewNop(), version)
}

// MigrateFS applies the pending migrations of fsys, as RunMigrations does
// with the embedded ones.
func MigrateFS(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS) error {
	return migrateFS(ctx, pool, zap.NewNop(), fsys, "")
}
