// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/sealing"
)

// A declarative client sends the same resource again and again. What is
// stored, and so the environment's revision, must not move for a write
// that changes nothing, sealed keys included; one that changes something
// is stored as before.
func TestStoreAdminKeepsWhatAnIdenticalWriteWouldReplace(t *testing.T) {
	sealer := sealing.New("test-passphrase-for-the-store-admin")
	c, store := storeClient(t, sealer)
	ctx := context.Background()
	clock := time.Unix(1_767_225_600, 0)
	c.store.now = func() time.Time { return clock }
	later := func() { clock = clock.Add(time.Minute) }

	for _, tc := range []struct {
		kind, id     string
		body, change string
		patch        string
	}{
		{"routes", "r1", `{"uri":"/orders","upstream":{"type":"roundrobin","nodes":{"127.0.0.1:80":1}}}`,
			`{"uri":"/orders/v2","upstream":{"type":"roundrobin","nodes":{"127.0.0.1:80":1}}}`, `{"uri":"/orders"}`},
		{"ssls", "s1", `{"cert":"CERT","key":"PRIVATE","snis":["a.test"]}`,
			`{"cert":"CERT","key":"OTHER","snis":["a.test"]}`, `{"snis":["a.test"]}`},
		{"secrets/vault", "v1", `{"uri":"http://v","prefix":"kv","token":"hvs.PLAIN"}`,
			`{"uri":"http://v","prefix":"kv","token":"hvs.NEW"}`, `{"prefix":"kv"}`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			stored := func() string {
				t.Helper()
				kind, id := tc.kind, tc.id
				if kind == "secrets/vault" {
					kind, id = "secrets", "vault/"+tc.id
				}
				return string(store.kinds[kind][id])
			}
			if _, err := c.CreateWithID(ctx, tc.kind, tc.id, json.RawMessage(tc.body)); err != nil {
				t.Fatal(err)
			}
			first := stored()

			later()
			if _, err := c.CreateWithID(ctx, tc.kind, tc.id, json.RawMessage(tc.body)); err != nil {
				t.Fatal(err)
			}
			if got := stored(); got != first {
				t.Errorf("the same PUT replaced what is stored:\n%s\n%s", first, got)
			}
			// What a patch sends is already there: nothing changes either.
			later()
			if _, err := c.Patch(ctx, tc.kind, tc.id, json.RawMessage(tc.patch)); err != nil {
				t.Fatal(err)
			}
			if got := stored(); got != first {
				t.Errorf("a patch with what is stored replaced it:\n%s\n%s", first, got)
			}

			later()
			if _, err := c.CreateWithID(ctx, tc.kind, tc.id, json.RawMessage(tc.change)); err != nil {
				t.Fatal(err)
			}
			changed := obj(t, json.RawMessage(stored()))
			if changed["update_time"] != float64(clock.Unix()) {
				t.Errorf("a change kept the old update_time: %v", changed["update_time"])
			}
			if changed["create_time"] != obj(t, json.RawMessage(first))["create_time"] {
				t.Errorf("a change moved create_time: %v", changed["create_time"])
			}
			if stored() == first {
				t.Error("a change was not stored")
			}
		})
	}
}
