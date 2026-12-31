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
// the install began. Only the transaction introducing the engine column
// can consume this mark to set the seed's initial engine.
func migrate(ctx context.Context, pool *pgxpool.Pool, logger *zap.Logger, before string) error {
	return migrateFS(ctx, pool, logger, migrations.FS, before)
}

// migrateFS is migrate with the migrations of fsys.
func migrateFS(ctx context.Context, pool *pgxpool.Pool, logger *zap.Logger, fsys fs.FS, before string) error {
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
	// Check before committing any pending migrations. In particular 52
	// changes the conflict targets used by the metrics writer at 51.
	if before == "" {
		if err := checkRetiredEngine(ctx, conn.Conn()); err != nil {
			return err
		}
	}
	if err := markFreshInstall(ctx, conn.Conn()); err != nil {
		return err
	}

	entries, err := fs.ReadDir(fsys, ".")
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

		content, err := fs.ReadFile(fsys, fileName)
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

		// Only a fresh install introducing the column itself can select
		// the initial engine. If an earlier binary applied 45, it may
		// already have served APISIX without touching the seed row.
		if fileName == "000045_environment_engine.up.sql" {
			if _, err := tx.Exec(ctx, initializeSeedEngine); err != nil {
				tx.Rollback(ctx)
				return fmt.Errorf("initializing the gateway engine: %w", err)
			}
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

// Before 45 every environment used APISIX. Before 13 the only one
// was the implicit default. Detect both before applying even the first
// pending migration so a refused upgrade can keep using the old writers.
func checkRetiredEngine(ctx context.Context, conn *pgx.Conn) error {
	var hasEnvs, hasEngine, marked, history bool
	if err := conn.QueryRow(ctx, `SELECT
		to_regclass('environments') IS NOT NULL,
		EXISTS (SELECT FROM pg_attribute WHERE attrelid = to_regclass('environments')
			AND attname = 'engine' AND NOT attisdropped),
		to_regclass('schema_fresh_install') IS NOT NULL,
		EXISTS (SELECT FROM schema_migrations)`).Scan(&hasEnvs, &hasEngine, &marked, &history); err != nil {
		return fmt.Errorf("checking for the environment engine: %w", err)
	}

	var slugs string
	if !hasEnvs {
		// No history yet or a new install interrupted before 13.
		if !history || marked {
			return nil
		}
		slugs = "'default'"
	} else {
		// Only use columns and tables that exist on this schema. These
		// predicates are constants, independent of environment data.
		predicate := "TRUE"
		switch {
		case hasEngine:
			predicate = "engine = 'apisix'"
		case marked:
			predicate = "(" + freshSeed + ") IS NOT TRUE"
		}
		if err := conn.QueryRow(ctx, `SELECT COALESCE(string_agg(quote_literal(slug), ', ' ORDER BY slug), '')
			FROM environments WHERE `+predicate).Scan(&slugs); err != nil {
			return fmt.Errorf("checking APISIX environments: %w", err)
		}
	}
	if slugs != "" {
		return fmt.Errorf("environments still on the apisix engine: %s. Move them to fuseone-gw on the previous release (see Moving off APISIX in the README)", slugs)
	}
	return nil
}

// Keep the preflight exception and the row initialized in 45 identical.
// An empty marker does not authorize any row.
const freshSeed = `slug = 'default' AND is_default
			AND created_at >= (SELECT started_at FROM schema_fresh_install)
			AND updated_at = created_at`

// Executed in 45's transaction, before its version is recorded. The
// originally published migration stays unchanged.
const initializeSeedEngine = `
DO $$
BEGIN
	IF to_regclass('schema_fresh_install') IS NOT NULL THEN
		UPDATE environments SET engine = 'fuseone-gw', updated_at = now()
		WHERE engine = 'apisix' AND ` + freshSeed + `;
		DROP TABLE schema_fresh_install;
	END IF;
END
$$;`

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
