// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"slices"
	"testing"
)

// grpc-transcode's protos are a resource of their own: editors manage them,
// viewers read them.
func TestRolesCoverProtos(t *testing.T) {
	pool, _ := testPool(t)
	ctx := context.Background()
	want := map[string][]string{
		"editor": {"protos:read", "protos:write"},
		"viewer": {"protos:read"},
	}
	for role, perms := range want {
		var got []string
		if err := pool.QueryRow(ctx, `SELECT ARRAY(SELECT jsonb_array_elements_text(permissions)) FROM roles WHERE name = $1`, role).Scan(&got); err != nil {
			t.Fatal(err)
		}
		for _, p := range perms {
			if !slices.Contains(got, p) {
				t.Errorf("%s lacks %s: %v", role, p, got)
			}
		}
	}
	var viewerWrites bool
	if err := pool.QueryRow(ctx, `SELECT permissions ? 'protos:write' FROM roles WHERE name = 'viewer'`).Scan(&viewerWrites); err != nil {
		t.Fatal(err)
	}
	if viewerWrites {
		t.Error("viewers must not write protos")
	}
}
