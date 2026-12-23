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
