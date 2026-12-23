// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Package sealing encrypts the secrets of the gateway configuration kept in
// Postgres (today: TLS private keys), which the control plane opens before it
// streams a snapshot to the data planes. Backend and control plane share the
// passphrase (GATEWAY_CONFIG_KEY); nothing else needs it.
package sealing

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Prefix marks a sealed value.
const Prefix = "$sealed:v1:"

// Sealer seals and opens values with AES-256-GCM.
type Sealer struct{ aead cipher.AEAD }

// New derives the key from a passphrase.
func New(passphrase string) *Sealer {
	key := sha256.Sum256([]byte("fuseone-gateway-config\x00" + passphrase))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		panic(err) // a 32-byte key always makes a cipher
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return &Sealer{aead: aead}
}

// Seal returns Prefix + base64(nonce + ciphertext).
func (s *Sealer) Seal(plain string) (string, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := s.aead.Seal(nonce, nonce, []byte(plain), nil)
	return Prefix + base64.StdEncoding.EncodeToString(out), nil
}

// Open reverses Seal.
func (s *Sealer) Open(sealed string) (string, error) {
	b64, ok := strings.CutPrefix(sealed, Prefix)
	if !ok {
		return "", errors.New("not a sealed value")
	}
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(data) < s.aead.NonceSize() {
		return "", errors.New("malformed sealed value")
	}
	n := s.aead.NonceSize()
	plain, err := s.aead.Open(nil, data[:n], data[n:], nil)
	if err != nil {
		return "", errors.New("cannot open the sealed value (wrong GATEWAY_CONFIG_KEY?)")
	}
	return string(plain), nil
}

// IsSealed reports whether v was sealed.
func IsSealed(v string) bool { return strings.HasPrefix(v, Prefix) }

// SealSSLKeys is the certificate to record: `readBack` (what APISIX returns,
// without private keys) with the keys of `sent` (the request body) sealed;
// keys the request did not send are taken from `previous` (the recorded
// value, already sealed) when it holds the same certificate.
func (s *Sealer) SealSSLKeys(readBack, sent, previous json.RawMessage) (json.RawMessage, error) {
	var out, in, prev map[string]any
	if err := json.Unmarshal(readBack, &out); err != nil || out == nil {
		return nil, fmt.Errorf("certificate: %w", err)
	}
	_ = json.Unmarshal(sent, &in)
	_ = json.Unmarshal(previous, &prev)
	if !sameCert(out, prev) {
		prev = nil
	}
	if key, ok := in["key"].(string); ok && key != "" {
		sealed, err := s.Seal(key)
		if err != nil {
			return nil, err
		}
		out["key"] = sealed
	} else if key, ok := prev["key"].(string); ok {
		out["key"] = key
	}
	if keys, ok := in["keys"].([]any); ok {
		sealed := make([]any, 0, len(keys))
		for _, k := range keys {
			str, _ := k.(string)
			v, err := s.Seal(str)
			if err != nil {
				return nil, err
			}
			sealed = append(sealed, v)
		}
		out["keys"] = sealed
	} else if keys, ok := prev["keys"].([]any); ok {
		out["keys"] = keys
	}
	return json.Marshal(out)
}

func sameCert(a, b map[string]any) bool {
	ja, _ := json.Marshal([]any{a["cert"], a["certs"]})
	jb, _ := json.Marshal([]any{b["cert"], b["certs"]})
	return b != nil && string(ja) == string(jb)
}

// KeepSSLKeys is `current` (a certificate read from APISIX, without keys)
// with the recorded keys of `previous`, when it holds the same certificate.
func KeepSSLKeys(current, previous json.RawMessage) json.RawMessage {
	var out, prev map[string]any
	if json.Unmarshal(current, &out) != nil || json.Unmarshal(previous, &prev) != nil || !sameCert(out, prev) {
		return current
	}
	changed := false
	for _, f := range []string{"key", "keys"} {
		if _, has := out[f]; !has && prev[f] != nil {
			out[f] = prev[f]
			changed = true
		}
	}
	if !changed {
		return current
	}
	b, err := json.Marshal(out)
	if err != nil {
		return current
	}
	return b
}

// OpenSnapshot opens the sealed keys of a snapshot's certificates. A
// certificate whose keys cannot be opened loses them (the data plane then
// skips it) and is reported.
func (s *Sealer) OpenSnapshot(snap json.RawMessage) (json.RawMessage, []string) {
	var all map[string]json.RawMessage
	var ssls []map[string]any
	if json.Unmarshal(snap, &all) != nil || json.Unmarshal(all["ssls"], &ssls) != nil || len(ssls) == 0 {
		return snap, nil
	}
	var problems []string
	for _, ssl := range ssls {
		err := s.openSSL(ssl)
		if err != nil {
			delete(ssl, "key")
			delete(ssl, "keys")
			problems = append(problems, fmt.Sprintf("ssl %v: %v", ssl["id"], err))
		}
	}
	raw, err := json.Marshal(ssls)
	if err != nil {
		return snap, []string{err.Error()}
	}
	all["ssls"] = raw
	out, err := json.Marshal(all)
	if err != nil {
		return snap, []string{err.Error()}
	}
	return out, problems
}

func (s *Sealer) openSSL(ssl map[string]any) error {
	if key, ok := ssl["key"].(string); ok && IsSealed(key) {
		plain, err := s.Open(key)
		if err != nil {
			return err
		}
		ssl["key"] = plain
	}
	if keys, ok := ssl["keys"].([]any); ok {
		for i, k := range keys {
			if str, ok := k.(string); ok && IsSealed(str) {
				plain, err := s.Open(str)
				if err != nil {
					return err
				}
				keys[i] = plain
			}
		}
	}
	return nil
}
