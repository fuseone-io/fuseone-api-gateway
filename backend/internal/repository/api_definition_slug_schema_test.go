// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"strings"
	"testing"

	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/migrations"
)

// The database holds the slug's rules too: one definition per slug, in the
// slug's grammar, and any number of definitions without one.
func TestApiDefinitionSlugsAreUniqueAndWellFormed(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	insert := func(slug any) error {
		_, err := pool.Exec(ctx, `INSERT INTO api_definitions (name, definition, slug) VALUES ('x', '{}', $1)`, slug)
		return err
	}
	for _, slug := range []any{nil, nil, "orders", "a", "orders-v2", strings.Repeat("a", 100)} {
		if err := insert(slug); err != nil {
			t.Errorf("slug %v refused: %v", slug, err)
		}
	}
	for _, slug := range []string{"orders", "Orders", "-orders", "orders-", "or ders", "or_ders", "", strings.Repeat("a", 101)} {
		if err := insert(slug); err == nil {
			t.Errorf("slug %q accepted", slug)
		}
	}

	down, err := migrations.FS.ReadFile("000068_api_definition_slugs.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, err := migrations.FS.ReadFile("000068_api_definition_slugs.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(down)); err != nil {
		t.Fatalf("down: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM api_definitions`).Scan(&n); err != nil || n != 6 {
		t.Fatalf("down kept %d definitions (%v), want 6", n, err)
	}
	if _, err := pool.Exec(ctx, string(up)); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if err := insert("orders"); err != nil {
		t.Errorf("after down and up, a slug is refused: %v", err)
	}
	if err := insert("orders"); err == nil {
		t.Error("after down and up, a slug is not unique")
	}
}
