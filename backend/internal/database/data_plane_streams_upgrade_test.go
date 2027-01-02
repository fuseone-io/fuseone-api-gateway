// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package database_test

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/database"
	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/migrations"
)

const streamsMigration = "000067_data_plane_streams"

// A stand-in for the 000066 reserved for another change, independent of
// this one: it may come before or after 000067.
var synthetic66 = &fstest.MapFile{Data: []byte(`CREATE TABLE synthetic_66 (id INT PRIMARY KEY);`)}

// migrationsWith is the embedded migrations, without those named in drop,
// with synthetic66 when with66.
func migrationsWith(t *testing.T, with66 bool, drop ...string) fs.FS {
	t.Helper()
	out := fstest.MapFS{}
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		skip := false
		for _, d := range drop {
			skip = skip || strings.HasPrefix(e.Name(), d)
		}
		if e.IsDir() || skip {
			continue
		}
		data, err := fs.ReadFile(migrations.FS, e.Name())
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = &fstest.MapFile{Data: data}
	}
	if with66 {
		out["000066_synthetic.up.sql"] = synthetic66
	}
	return out
}

func tables(t *testing.T, pool *pgxpool.Pool, names ...string) bool {
	t.Helper()
	for _, n := range names {
		var ok bool
		if err := pool.QueryRow(context.Background(), `SELECT to_regclass($1) IS NOT NULL`, n).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		if !ok {
			return false
		}
	}
	return true
}

// leaseColumn: 000073 and 000076 add their columns to data_plane_streams,
// in either order.
func leaseColumn(t *testing.T, pool *pgxpool.Pool) bool {
	t.Helper()
	var ok bool
	if err := pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_name = 'data_plane_streams' AND column_name = 'confirmed_lease_revision')
		AND EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_name = 'data_plane_streams' AND column_name = 'cache_unsafe')`).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestTheStreamsMigrationArrivesInEitherOrderWith66(t *testing.T) {
	ctx := context.Background()
	// 000067 first, the 000066 later.
	pool, _ := testdb.Empty(t)
	if err := database.MigrateFS(ctx, pool, migrationsWith(t, false)); err != nil {
		t.Fatal(err)
	}
	if !tables(t, pool, "data_plane_streams", "control_plane_instances") || tables(t, pool, "synthetic_66") {
		t.Fatal("after 000067 alone")
	}
	if err := database.MigrateFS(ctx, pool, migrationsWith(t, true)); err != nil {
		t.Fatal(err)
	}
	if !tables(t, pool, "data_plane_streams", "synthetic_66") || !leaseColumn(t, pool) {
		t.Fatal("000066 after 000067")
	}
	// 000066 first, 000067 later.
	other, _ := testdb.Empty(t)
	if err := database.MigrateFS(ctx, other, migrationsWith(t, true, streamsMigration)); err != nil {
		t.Fatal(err)
	}
	if tables(t, other, "data_plane_streams") || !tables(t, other, "synthetic_66") {
		t.Fatal("after 000066 alone")
	}
	if err := database.MigrateFS(ctx, other, migrationsWith(t, true)); err != nil {
		t.Fatal(err)
	}
	if !tables(t, other, "data_plane_streams", "control_plane_instances", "synthetic_66") || !leaseColumn(t, other) {
		t.Fatal("000067 after 000066 (and after 000073)")
	}
}

func TestTheStreamsMigrationGoesBackAndComesAgain(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t) // a clean install
	if !tables(t, pool, "data_plane_streams", "control_plane_instances") {
		t.Fatal("clean install")
	}
	read := func(name string) string {
		t.Helper()
		b, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO control_plane_instances (instance_id) VALUES (gen_random_uuid())`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, read(streamsMigration+".down.sql")); err != nil {
		t.Fatal(err)
	}
	if tables(t, pool, "data_plane_streams") || tables(t, pool, "control_plane_instances") || !tables(t, pool, "data_planes") {
		t.Fatal("down")
	}
	if _, err := pool.Exec(ctx, read(streamsMigration+".up.sql")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, read(streamsMigration+".up.sql")); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if !tables(t, pool, "data_plane_streams", "control_plane_instances") {
		t.Fatal("up after down")
	}
}
