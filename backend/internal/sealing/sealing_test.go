// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSealOpen(t *testing.T) {
	s := New("passphrase")
	sealed, err := s.Seal("-----BEGIN PRIVATE KEY-----\nabc\n")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sealed, Prefix) || strings.Contains(sealed, "PRIVATE") {
		t.Fatalf("sealed %q", sealed)
	}
	again, _ := s.Seal("-----BEGIN PRIVATE KEY-----\nabc\n")
	if again == sealed {
		t.Fatal("sealing is not randomized")
	}
	plain, err := s.Open(sealed)
	if err != nil || plain != "-----BEGIN PRIVATE KEY-----\nabc\n" {
		t.Fatalf("open: %q %v", plain, err)
	}
	if _, err := New("other").Open(sealed); err == nil {
		t.Fatal("opened with the wrong key")
	}
	if _, err := s.Open("plain text"); err == nil {
		t.Fatal("opened an unsealed value")
	}
}

func TestSSLKeysAreSealedAndOpened(t *testing.T) {
	s := New("k")
	sent := json.RawMessage(`{"cert":"C","key":"K1","certs":["C2"],"keys":["K2"],"snis":["a"]}`)
	readBack := json.RawMessage(`{"id":"1","cert":"C","certs":["C2"],"snis":["a"]}`)

	stored, err := s.SealSSLKeys(readBack, sent, nil)
	if err != nil {
		t.Fatal(err)
	}
	// each key is sealed: the field holds a sealed value, never the key
	// (looking for "K1" in the whole text would also find it, now and then,
	// in the random base64 of a sealed value)
	var v map[string]any
	if err := json.Unmarshal(stored, &v); err != nil {
		t.Fatal(err)
	}
	keys, _ := v["keys"].([]any)
	if v["id"] != "1" || len(keys) != 1 {
		t.Fatalf("stored %v", v)
	}
	for _, sealed := range []any{v["key"], keys[0]} {
		text, _ := sealed.(string)
		if !strings.HasPrefix(text, Prefix) || text == Prefix+"K1" || text == Prefix+"K2" {
			t.Fatalf("a key is not sealed: %q", sealed)
		}
	}

	// a write that does not send the key keeps the recorded one
	kept, err := s.SealSSLKeys(json.RawMessage(`{"id":"1","cert":"C","certs":["C2"],"snis":["b"]}`), json.RawMessage(`{"snis":["b"]}`), stored)
	if err != nil {
		t.Fatal(err)
	}
	var k map[string]any
	_ = json.Unmarshal(kept, &k)
	if k["key"] != v["key"] || k["snis"].([]any)[0] != "b" {
		t.Fatalf("kept %v", k)
	}

	snap := json.RawMessage(`{"routes":[],"ssls":[` + string(stored) + `,{"id":"bad","cert":"C","key":"` + Prefix + `xx"}]}`)
	opened, problems := s.OpenSnapshot(snap)
	var o struct {
		SSLs []map[string]any `json:"ssls"`
	}
	_ = json.Unmarshal(opened, &o)
	if o.SSLs[0]["key"] != "K1" || o.SSLs[0]["keys"].([]any)[0] != "K2" {
		t.Fatalf("opened %v", o.SSLs[0])
	}
	if _, has := o.SSLs[1]["key"]; has || len(problems) != 1 || !strings.Contains(problems[0], "bad") {
		t.Fatalf("an unreadable key must be dropped and reported: %v %v", o.SSLs[1], problems)
	}
}

func TestKeysAreKeptOnlyForTheSameCertificate(t *testing.T) {
	prev := json.RawMessage(`{"cert":"C","key":"$sealed:v1:A"}`)
	kept := KeepSSLKeys(json.RawMessage(`{"cert":"C","snis":["x"]}`), prev)
	var v map[string]any
	_ = json.Unmarshal(kept, &v)
	if v["key"] != "$sealed:v1:A" || v["snis"] == nil {
		t.Fatalf("kept %v", v)
	}
	other := KeepSSLKeys(json.RawMessage(`{"cert":"D"}`), prev)
	if string(other) != `{"cert":"D"}` {
		t.Fatalf("other certificate %s", other)
	}
	s := New("k")
	sealed, _ := s.SealSSLKeys(json.RawMessage(`{"cert":"D"}`), json.RawMessage(`{"cert":"D"}`), prev)
	if strings.Contains(string(sealed), "key") {
		t.Fatalf("new certificate without a key kept the old one: %s", sealed)
	}
}

func TestSecretManagerCredentialsAreSealed(t *testing.T) {
	s := New("k")
	sealedField := func(t *testing.T, v map[string]any, path ...string) string {
		t.Helper()
		var cur any = v
		for _, p := range path {
			cur = cur.(map[string]any)[p]
		}
		text, _ := cur.(string)
		if !IsSealed(text) {
			t.Fatalf("%v is not sealed: %q", path, text)
		}
		plain, err := s.Open(text)
		if err != nil {
			t.Fatal(err)
		}
		return plain
	}
	for _, tc := range []struct {
		id, value string
		check     func(t *testing.T, v map[string]any)
	}{
		{"vault/1", `{"uri":"https://v","prefix":"kv","token":"hvs.T"}`, func(t *testing.T, v map[string]any) {
			if sealedField(t, v, "token") != "hvs.T" || v["uri"] != "https://v" {
				t.Fatalf("vault %v", v)
			}
		}},
		{"aws/1", `{"region":"r","access_key_id":"AK","secret_access_key":"SK","session_token":"ST"}`, func(t *testing.T, v map[string]any) {
			if sealedField(t, v, "secret_access_key") != "SK" || sealedField(t, v, "session_token") != "ST" || v["access_key_id"] != "AK" {
				t.Fatalf("aws %v", v)
			}
		}},
		{"gcp/1", `{"auth_config":{"client_email":"e","private_key":"PK","project_id":"p"}}`, func(t *testing.T, v map[string]any) {
			if sealedField(t, v, "auth_config", "private_key") != "PK" || v["auth_config"].(map[string]any)["client_email"] != "e" {
				t.Fatalf("gcp %v", v)
			}
		}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			out, err := s.SealSecretCredentials(tc.id, json.RawMessage(tc.value))
			if err != nil {
				t.Fatal(err)
			}
			var v map[string]any
			if err := json.Unmarshal(out, &v); err != nil {
				t.Fatal(err)
			}
			tc.check(t, v)
			// sealing again leaves the sealed value as it is
			again, err := s.SealSecretCredentials(tc.id, out)
			if err != nil || string(again) != string(out) {
				t.Fatalf("sealed twice: %s -> %s (%v)", out, again, err)
			}
		})
	}

	// references are not secrets: they stay readable
	out, err := s.SealSecretCredentials("vault/1", json.RawMessage(`{"token":"$env://VAULT_TOKEN"}`))
	if err != nil || string(out) != `{"token":"$env://VAULT_TOKEN"}` {
		t.Fatalf("reference sealed: %s %v", out, err)
	}
	// a type that is not a secret manager is left alone
	out, err = s.SealSecretCredentials("other/1", json.RawMessage(`{"token":"t"}`))
	if err != nil || string(out) != `{"token":"t"}` {
		t.Fatalf("unknown type changed: %s %v", out, err)
	}
	if HasPlainSecretCredentials("vault/1", json.RawMessage(`{"token":"t"}`)) != true ||
		HasPlainSecretCredentials("vault/1", json.RawMessage(`{"token":"$ENV://T"}`)) ||
		HasPlainSecretCredentials("aws/1", json.RawMessage(`{"region":"r"}`)) {
		t.Fatal("HasPlainSecretCredentials")
	}
}

func TestSnapshotsOpenSecretManagerCredentials(t *testing.T) {
	s := New("k")
	vault, _ := s.SealSecretCredentials("vault/1", json.RawMessage(`{"id":"vault/1","uri":"https://v","prefix":"kv","token":"T"}`))
	gcp, _ := s.SealSecretCredentials("gcp/1", json.RawMessage(`{"id":"gcp/1","auth_config":{"client_email":"e","private_key":"PK","project_id":"p"}}`))
	snap := json.RawMessage(`{"routes":[],"secrets":[` + string(vault) + `,` + string(gcp) +
		`,{"id":"aws/bad","region":"r","access_key_id":"AK","secret_access_key":"` + Prefix + `xx"}` +
		`,{"id":"vault/env","uri":"https://v","prefix":"kv","token":"$env://T"}]}`)
	opened, problems := s.OpenSnapshot(snap)
	var o struct {
		Secrets []map[string]any `json:"secrets"`
	}
	if err := json.Unmarshal(opened, &o); err != nil {
		t.Fatal(err)
	}
	if o.Secrets[0]["token"] != "T" || o.Secrets[1]["auth_config"].(map[string]any)["private_key"] != "PK" {
		t.Fatalf("opened %v", o.Secrets)
	}
	if _, has := o.Secrets[2]["secret_access_key"]; has || o.Secrets[2]["access_key_id"] != "AK" {
		t.Fatalf("an unreadable credential must be dropped, the rest kept: %v", o.Secrets[2])
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "aws/bad") {
		t.Fatalf("problems %v", problems)
	}
	if o.Secrets[3]["token"] != "$env://T" {
		t.Fatalf("a reference must pass as it is: %v", o.Secrets[3])
	}
}
