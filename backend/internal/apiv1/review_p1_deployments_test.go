// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"testing"
)

// The confirmation of a global close must refer to the representation
// the operator reviewed, even when only the deployed set changed.
func TestReviewP1DeploymentChangesThePlanETag(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	api, plan, _ := published(t, x, admin, "revision-check")
	path := "/apis/" + api + "/plans/" + plan
	before := x.call("GET", path, admin, "", nil, 200)
	if len(before.data(t)["deployments"].([]any)) != 0 {
		t.Fatal("unexpected initial deployment")
	}
	x.call("POST", "/apis/"+api+"/adhesion", admin, x.env.String(),
		map[string]any{"offline_window_seconds": 900, "unlisted_nodes_retired": true}, 200)
	after := x.call("GET", path, admin, "", nil, 200)
	if len(after.data(t)["deployments"].([]any)) != 1 {
		t.Fatal("deployment missing")
	}
	old, fresh := before.header.Get("ETag"), after.header.Get("ETag")
	t.Logf("deployment count 0 -> 1, ETag %s -> %s", old, fresh)
	if old == fresh {
		t.Error("strong ETag stayed the same after the deployments changed")
	}
	x.callWith("POST", path+"/close", admin, "", match(old), nil, 412)
}

func TestReviewP1ClosedPlanHasNoServingEnvironment(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	api, plan, _ := published(t, x, admin, "closed-deployments")
	path := "/apis/" + api + "/plans/" + plan
	x.call("POST", "/apis/"+api+"/adhesion", admin, x.env.String(),
		map[string]any{"offline_window_seconds": 900, "unlisted_nodes_retired": true}, 200)
	deployed := x.call("GET", path, admin, "", nil, 200)
	x.callWith("POST", path+"/close", admin, "", match(deployed.header.Get("ETag")), nil, 200)
	closed := x.call("GET", path, admin, "", nil, 200).data(t)
	if closed["status"] != "closed" {
		t.Fatal("plan was not closed")
	}
	if n := len(closed["deployments"].([]any)); n != 0 {
		t.Errorf("closed plan still lists %d serving environment(s)", n)
	}
}
