// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/sealing"
)

func TestStoredSecretManagerCredentialsInClearAreSealed(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	store, other := newMemStore(a), newMemStore(b)
	store.bucket(a, "secrets")["vault/1"] = json.RawMessage(`{"id":"vault/1","uri":"http://v","prefix":"kv","token":"hvs.OLD"}`)
	store.bucket(a, "secrets")["aws/env"] = json.RawMessage(`{"id":"aws/env","region":"r","access_key_id":"AK","secret_access_key":"$env://S"}`)
	other.bucket(b, "secrets")["gcp/1"] = json.RawMessage(`{"id":"gcp/1","auth_config":{"client_email":"e","private_key":"PK","project_id":"p"}}`)
	untouched := string(store.bucket(a, "secrets")["aws/env"])
	sealer := sealing.New("k")

	n, err := SealStoredSecretCredentials(context.Background(), store, []uuid.UUID{a}, sealer)
	if err != nil || n != 1 {
		t.Fatalf("sealed %d (%v)", n, err)
	}
	if n, err := SealStoredSecretCredentials(context.Background(), other, []uuid.UUID{b}, sealer); err != nil || n != 1 {
		t.Fatalf("sealed %d (%v)", n, err)
	}
	for _, raw := range []json.RawMessage{store.bucket(a, "secrets")["vault/1"], other.bucket(b, "secrets")["gcp/1"]} {
		if strings.Contains(string(raw), "hvs.OLD") || strings.Contains(string(raw), `"PK"`) {
			t.Fatalf("still in clear: %s", raw)
		}
	}
	var v map[string]any
	_ = json.Unmarshal(store.bucket(a, "secrets")["vault/1"], &v)
	if plain, err := sealer.Open(v["token"].(string)); err != nil || plain != "hvs.OLD" || v["uri"] != "http://v" {
		t.Fatalf("vault %v (%v)", v, err)
	}
	if string(store.bucket(a, "secrets")["aws/env"]) != untouched {
		t.Fatal("a manager without credentials in clear was rewritten")
	}
	writes := store.writes
	if n, err := SealStoredSecretCredentials(context.Background(), store, []uuid.UUID{a}, sealer); err != nil || n != 0 || store.writes != writes {
		t.Fatalf("a second pass wrote %d (%v)", n, err)
	}
}

func TestSealStoredCredentialsSkipsConcurrentChangesAndContinues(t *testing.T) {
	for _, action := range []string{"delete", "seal"} {
		t.Run(action, func(t *testing.T) {
			env := uuid.New()
			store := newMemStore(env)
			sealer := sealing.New("test-key")
			b := store.bucket(env, "secrets")
			b["vault/a"] = json.RawMessage(`{"id":"vault/a","token":"fixture-a"}`)
			b["vault/b"] = json.RawMessage(`{"id":"vault/b","token":"fixture-b"}`)
			racing := &interleaved{AdminStore: store, before: func() {
				if action == "delete" {
					delete(b, "vault/a")
					return
				}
				raw, err := sealer.SealSecretCredentials("vault/a", b["vault/a"])
				if err != nil {
					t.Fatal(err)
				}
				b["vault/a"] = raw
			}}
			n, err := SealStoredSecretCredentials(context.Background(), racing, []uuid.UUID{env}, sealer)
			if err != nil || n != 1 || store.writes != 1 || sealing.HasPlainSecretCredentials("vault/b", b["vault/b"]) {
				t.Fatalf("want only vault/b migrated; count=%d writes=%d err=%v", n, store.writes, err)
			}
			if action == "delete" && b["vault/a"] != nil {
				t.Fatal("a deleted manager came back")
			}
		})
	}
}
