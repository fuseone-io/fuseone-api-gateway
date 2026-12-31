// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"testing"

	"github.com/fuseone/api-gateway/internal/sealing"
)

// What decides that a write changes nothing: its update_time does not
// count, two seals of one secret are the same secret, and nothing else is
// overlooked, a sealed value and the same text in clear included.
func TestStoreAdminTellsAnUnchangedWrite(t *testing.T) {
	sealer := sealing.New("test-passphrase-for-the-store-admin")
	a := &storeAdmin{sealer: sealer}
	seal := func(s string) string {
		t.Helper()
		v, err := sealer.Seal(s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	doc := func(m map[string]any) json.RawMessage {
		t.Helper()
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	key := seal("PRIVATE")
	for _, tc := range []struct {
		name       string
		prev, next json.RawMessage
		want       bool
	}{
		{"update_time only", doc(map[string]any{"uri": "/a", "update_time": 1}), doc(map[string]any{"uri": "/a", "update_time": 2}), true},
		{"keys reordered", json.RawMessage(`{"a":1,"b":[1,2]}`), json.RawMessage(`{"b":[1,2],"a":1}`), true},
		{"two seals of one key", doc(map[string]any{"key": key}), doc(map[string]any{"key": seal("PRIVATE")}), true},
		{"seals nested in a list", doc(map[string]any{"keys": []any{key}}), doc(map[string]any{"keys": []any{seal("PRIVATE")}}), true},
		{"another key", doc(map[string]any{"key": key}), doc(map[string]any{"key": seal("OTHER")}), false},
		{"sealed and in clear", doc(map[string]any{"key": key}), doc(map[string]any{"key": "PRIVATE"}), false},
		{"a seal that does not open", doc(map[string]any{"key": sealing.Prefix + "x"}), doc(map[string]any{"key": sealing.Prefix + "y"}), false},
		{"a large number", json.RawMessage(`{"n":9007199254740993}`), json.RawMessage(`{"n":9007199254740992}`), false},
		{"1 and 1.0", json.RawMessage(`{"n":1}`), json.RawMessage(`{"n":1.0}`), false},
		{"a field added", json.RawMessage(`{"uri":"/a"}`), json.RawMessage(`{"uri":"/a","desc":""}`), false},
		{"a field removed", json.RawMessage(`{"uri":"/a","desc":""}`), json.RawMessage(`{"uri":"/a"}`), false},
		{"not an object", json.RawMessage(`[]`), json.RawMessage(`[]`), false},
	} {
		if got := a.unchanged(tc.prev, tc.next); got != tc.want {
			t.Errorf("%s: unchanged = %v, want %v", tc.name, got, tc.want)
		}
	}
}
