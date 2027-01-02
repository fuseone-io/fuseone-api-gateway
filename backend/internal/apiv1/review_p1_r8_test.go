// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"encoding/json"
	"testing"
)

// The UI can receive a successful revocation followed by a refusal to
// read the panel. Rotation also needs an accepted subscription, even when
// the caller has write permission and uses its current version.
func TestReviewP1R8KeyManagementHTTP(t *testing.T) {
	x := newExchange(t)
	_, admin := x.user("admin", "*")
	_, writer := x.user("key-writer", "plan_keys:write")
	_, reader := x.user("subscriptions-reader", "plan_subscriptions:read")
	env := x.env.String()
	_, plan, app := published(t, x, admin, "key-dialog")
	sub := x.call("POST", "/plan-subscriptions", admin, env, map[string]any{"plan_id": plan, "application_id": app}, 201)
	path := "/plan-subscriptions/" + sub.data(t)["id"].(string)
	version := etagOf(t, x.callWith("POST", path+"/approve", admin, env, match(etagOf(t, sub)), nil, 200))
	issued := x.callWith("POST", path+"/keys", admin, env, match(version), map[string]any{}, 201)
	revoke := "/plan-keys/" + issued.data(t)["key"].(map[string]any)["id"].(string) + "/revoke"
	x.call("GET", path+"/keys", reader, env, nil, 200)
	x.call("POST", revoke, reader, env, map[string]any{}, 403)
	x.call("POST", revoke, writer, env, map[string]any{}, 200)
	x.call("GET", "/plan-subscriptions", writer, env, nil, 403)
	x.call("GET", path+"/keys", writer, env, nil, 403)
	t.Log("reader: metadata 200, revoke 403. Key writer: revoke 200, subscription list 403, key list 403")
	cur := x.call("GET", path, admin, env, nil, 200)
	closed := x.callWith("POST", path+"/close", admin, env, match(etagOf(t, cur)), nil, 200)
	fresh := etagOf(t, closed)
	x.callWith("POST", path+"/keys", writer, env, match(version), map[string]any{"rotate": true}, 412)
	x.callWith("POST", path+"/keys", writer, env, match(fresh), map[string]any{"rotate": true}, 409)
	list := x.call("GET", path+"/keys", reader, env, nil, 200)
	var result struct {
		Data []struct {
			RevokedAt *string `json:"revoked_at"`
		}
	}
	if err := json.Unmarshal(list.body, &result); err != nil || len(result.Data) != 1 || result.Data[0].RevokedAt == nil {
		t.Fatal("expected exactly the revoked key")
	}
	t.Log("closed: rotation 412 with stale version, 409 with current version. Only the revoked key remains")
}
