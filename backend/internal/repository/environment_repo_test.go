// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"testing"

	"github.com/fuseone/api-gateway/internal/model"
)

// Environments are on fuseone-gw unless told otherwise, and their engine
// is kept by updates that do not name one.
func TestEnvironmentEngine(t *testing.T) {
	pool, _ := testPool(t)
	ctx := context.Background()
	repo := NewEnvironmentRepository(pool)

	old := &model.Environment{Name: "Old", Slug: "old", AdminURL: "http://apisix:9180"}
	if err := repo.Create(ctx, old); err != nil {
		t.Fatal(err)
	}
	if old.Engine != "fuseone-gw" {
		t.Fatalf("default engine %q", old.Engine)
	}
	gw := &model.Environment{Name: "GW", Slug: "gw", Engine: "fuseone-gw"}
	if err := repo.Create(ctx, gw); err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetByID(ctx, gw.ID)
	if err != nil || got.Engine != "fuseone-gw" {
		t.Fatalf("read back %+v %v", got, err)
	}

	got.Name, got.Engine = "Renamed", ""
	if err := repo.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	if again, _ := repo.GetByID(ctx, gw.ID); again.Engine != "fuseone-gw" || again.Name != "Renamed" {
		t.Fatalf("after update %+v", again)
	}
	old.Engine = "fuseone-gw"
	if err := repo.Update(ctx, old); err != nil {
		t.Fatal(err)
	}
	if moved, _ := repo.GetByID(ctx, old.ID); moved.Engine != "fuseone-gw" {
		t.Fatalf("moved %+v", moved)
	}
	old.Engine = "nginx"
	if err := repo.Update(ctx, old); err == nil {
		t.Fatal("an unknown engine was stored")
	}
	list, err := repo.List(ctx)
	if err != nil || len(list) < 2 {
		t.Fatalf("list %v %v", list, err)
	}
}
