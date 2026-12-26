// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// MigrateBefore applies the migrations before version, as RunMigrations
// does: a database left at an earlier release.
func MigrateBefore(ctx context.Context, pool *pgxpool.Pool, version string) error {
	return migrate(ctx, pool, zap.NewNop(), version)
}
