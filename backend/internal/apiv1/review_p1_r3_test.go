// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"context"
	"testing"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

func TestReviewP1R3EnvironmentDeletionChangesThePlanETag(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	api, plan, _ := published(t, x, admin, "removed-env")
	path := "/apis/" + api + "/plans/" + plan
	second := testdb.Env(t, x.pool, "removed")
	for _, env := range []string{x.env.String(), second.String()} {
		x.call("POST", "/apis/"+api+"/adhesion", admin, env,
			map[string]any{"offline_window_seconds": 900, "unlisted_nodes_retired": true}, 200)
	}
	before := x.call("GET", path, admin, "", nil, 200)
	if len(before.data(t)["deployments"].([]any)) != 2 {
		t.Fatal("expected two deployments")
	}
	if err := repository.NewEnvironmentRepository(x.pool).Delete(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	after := x.call("GET", path, admin, "", nil, 200)
	if len(after.data(t)["deployments"].([]any)) != 1 {
		t.Fatal("expected one deployment")
	}
	old, fresh := before.header.Get("ETag"), after.header.Get("ETag")
	t.Logf("deployments 2 -> 1, ETag %s -> %s", old, fresh)
	if old == fresh {
		t.Error("strong ETag stayed the same after the environment was deleted")
	}
	x.callWith("POST", path+"/close", admin, "", match(old), nil, 412)
	if old != fresh {
		x.callWith("POST", path+"/close", admin, "", match(fresh), nil, 200)
	}
}
