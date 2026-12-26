// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database

import (
	"context"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/migrations"
)

// migrationLock serializes the runners of one database (replicas starting
// together): pg_advisory_lock key.
const migrationLock = 0x66756f6e65 // "fuone"

// RunMigrations applies the migrations not yet recorded in
// schema_migrations, each in its own transaction, one runner at a time.
func RunMigrations(ctx context.Context, pool *pgxpool.Pool, logger *zap.Logger) error {
	return migrate(ctx, pool, logger, "")
}

// migrate applies the pending migrations sorted before `before` (all,
// when empty). On a new database (no history and no tables of the
// application) it first leaves a mark, schema_fresh_install, with the time
// the install began: a later migration can tell the rows the install
// itself seeded (000053 consumes it).
func migrate(ctx context.Context, pool *pgxpool.Pool, logger *zap.Logger, before string) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquiring a connection for migrations: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationLock); err != nil {
		return fmt.Errorf("taking the migration lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", migrationLock)
	}()

	if _, err := conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)
	`); err != nil {
		return fmt.Errorf("creating schema_migrations table: %w", err)
	}
	if err := markFreshInstall(ctx, conn.Conn()); err != nil {
		return err
	}

	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("reading migrations directory: %w", err)
	}

	var upFiles []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".up.sql") &&
			(before == "" || entry.Name() < before) {
			upFiles = append(upFiles, entry.Name())
		}
	}
	sort.Strings(upFiles)

	for _, fileName := range upFiles {
		var exists bool
		err := conn.QueryRow(ctx,
			"SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version = $1)",
			fileName,
		).Scan(&exists)
		if err != nil {
			return fmt.Errorf("checking migration %s: %w", fileName, err)
		}

		if exists {
			continue
		}

		content, err := fs.ReadFile(migrations.FS, fileName)
		if err != nil {
			return fmt.Errorf("reading migration %s: %w", fileName, err)
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("beginning transaction for %s: %w", fileName, err)
		}

		if _, err := tx.Exec(ctx, string(content)); err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("executing migration %s: %w", fileName, err)
		}

		if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version) VALUES ($1)", fileName); err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("recording migration %s: %w", fileName, err)
		}

		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("committing migration %s: %w", fileName, err)
		}

		logger.Info("applied migration", zap.String("version", fileName))
	}

	return nil
}

// markFreshInstall leaves the fresh-install mark on a new database: no
// migration recorded and no table but the runner's own. A database with
// application tables is an earlier installation, whatever its history
// says.
func markFreshInstall(ctx context.Context, conn *pgx.Conn) error {
	var fresh bool
	err := conn.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM schema_migrations)
		AND NOT EXISTS (SELECT 1 FROM pg_tables WHERE schemaname = current_schema()
			AND tablename NOT IN ('schema_migrations', 'schema_fresh_install'))`).Scan(&fresh)
	if err != nil {
		return fmt.Errorf("checking for a new database: %w", err)
	}
	if !fresh {
		return nil
	}
	_, err = conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_fresh_install (
			started_at TIMESTAMPTZ NOT NULL DEFAULT now());
		INSERT INTO schema_fresh_install SELECT WHERE NOT EXISTS (SELECT 1 FROM schema_fresh_install)`)
	if err != nil {
		return fmt.Errorf("marking a new database: %w", err)
	}
	return nil
}

func Pending(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return nil, fmt.Errorf("reading migrations directory: %w", err)
	}
	applied := map[string]bool{}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('schema_migrations') IS NOT NULL`).Scan(&exists); err != nil {
		return nil, err
	}
	if exists {
		rows, err := pool.Query(ctx, `SELECT version FROM schema_migrations`)
		if err != nil {
			return nil, err
		}
		versions, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			applied[v] = true
		}
	}
	var pending []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".up.sql") && !applied[e.Name()] {
			pending = append(pending, e.Name())
		}
	}
	sort.Strings(pending)
	return pending, nil
}
