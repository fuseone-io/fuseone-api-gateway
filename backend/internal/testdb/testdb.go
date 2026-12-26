// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Package testdb gives tests a fresh, migrated Postgres database.
package testdb

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/database"
)

// Pool creates a database on the server of TEST_DATABASE_URL, migrates it
// and drops it when the test ends; returns a pool and the database's DSN.
// Without TEST_DATABASE_URL the test is skipped.
func Pool(t testing.TB) (*pgxpool.Pool, string) {
	t.Helper()
	pool, dsn := Empty(t)
	if err := database.RunMigrations(context.Background(), pool, zap.NewNop()); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return pool, dsn
}

// Empty is Pool without the migrations: an empty database.
func Empty(t testing.TB) (*pgxpool.Pool, string) {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connecting to %s: %v", base, err)
	}
	name := fmt.Sprintf("gwtest_%d", rand.Int64())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("creating database: %v", err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	dsn := u.String()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		_ = admin.Close(ctx)
	})
	return pool, dsn
}

// Env creates an environment named and slugged `slug`.
func Env(t testing.TB, pool *pgxpool.Pool, slug string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(context.Background(),
		`INSERT INTO environments (name, slug, admin_url) VALUES ($1, $1, '') RETURNING id`, slug).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
