// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Package sealing encrypts the secrets of the gateway configuration kept in
// Postgres (TLS private keys and the credentials of secret managers), which
// the control plane opens before it streams a snapshot to the data planes. Backend and control plane share the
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

	"github.com/fuseone/api-gateway/internal/jsonvalue"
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
	if err := jsonvalue.Decode(readBack, &out); err != nil || out == nil {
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

// OpenSnapshot opens the sealed values of a snapshot: its certificates'
// keys and its secret managers' credentials. A certificate whose keys cannot
// be opened loses them and is skipped by the data plane. Omit a manager if
// any credential fails to open, including an optional session token.
// Report each failure.
func (s *Sealer) OpenSnapshot(snap json.RawMessage) (json.RawMessage, []string) {
	var all map[string]json.RawMessage
	if json.Unmarshal(snap, &all) != nil {
		return snap, nil
	}
	var problems []string
	changed := false
	var ssls []map[string]any
	if jsonvalue.Decode(all["ssls"], &ssls) == nil && len(ssls) > 0 {
		for _, ssl := range ssls {
			if err := s.openSSL(ssl); err != nil {
				delete(ssl, "key")
				delete(ssl, "keys")
				problems = append(problems, fmt.Sprintf("ssl %v: %v", ssl["id"], err))
			}
		}
		raw, err := json.Marshal(ssls)
		if err != nil {
			return snap, []string{err.Error()}
		}
		all["ssls"], changed = raw, true
	}
	var managers []map[string]any
	if jsonvalue.Decode(all["secrets"], &managers) == nil && len(managers) > 0 {
		usable := managers[:0]
		for _, m := range managers {
			complete := true
			id, _ := m["id"].(string)
			for _, path := range credentialPaths(id) {
				v, _ := lookup(m, path).(string)
				if !IsSealed(v) {
					continue
				}
				plain, err := s.Open(v)
				if err != nil {
					complete = false
					problems = append(problems, fmt.Sprintf("secret manager %s: %s: %v", id, strings.Join(path, "."), err))
					continue
				}
				set(m, path, plain)
			}
			if complete {
				usable = append(usable, m)
			}
		}
		raw, err := json.Marshal(usable)
		if err != nil {
			return snap, []string{err.Error()}
		}
		all["secrets"], changed = raw, true
	}
	if !changed {
		return snap, problems
	}
	out, err := json.Marshal(all)
	if err != nil {
		return snap, []string{err.Error()}
	}
	return out, problems
}

// SecretCredentials are the credential fields of each secret manager type,
// as paths in its settings. A manager's id is <type>/<name>.
var SecretCredentials = map[string][][]string{
	"vault": {{"token"}},
	"aws":   {{"secret_access_key"}, {"session_token"}},
	"gcp":   {{"auth_config", "private_key"}},
}

func credentialPaths(id string) [][]string {
	typ, _, _ := strings.Cut(id, "/")
	return SecretCredentials[typ]
}

// IsReference tells a reference to a value ($env://, $secret://), which is
// not itself a secret, from the value.
func IsReference(s string) bool {
	l := strings.ToLower(s)
	return strings.HasPrefix(l, "$env://") || strings.HasPrefix(l, "$secret://")
}

// plainCredential: a credential held in clear (not sealed, not a reference).
func plainCredential(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok && s != "" && !IsSealed(s) && !IsReference(s)
}

// HasPlainSecretCredentials reports whether the settings of the secret
// manager id hold a credential in clear.
func HasPlainSecretCredentials(id string, value json.RawMessage) bool {
	var m map[string]any
	if jsonvalue.Decode(value, &m) != nil {
		return false
	}
	for _, path := range credentialPaths(id) {
		if _, plain := plainCredential(lookup(m, path)); plain {
			return true
		}
	}
	return false
}

// SealSecretCredentials is the settings of the secret manager id with its
// credentials sealed; sealed values and references are left as they are.
func (s *Sealer) SealSecretCredentials(id string, value json.RawMessage) (json.RawMessage, error) {
	if !HasPlainSecretCredentials(id, value) {
		return value, nil
	}
	var m map[string]any
	if err := jsonvalue.Decode(value, &m); err != nil {
		return nil, err
	}
	for _, path := range credentialPaths(id) {
		plain, ok := plainCredential(lookup(m, path))
		if !ok {
			continue
		}
		sealed, err := s.Seal(plain)
		if err != nil {
			return nil, err
		}
		set(m, path, sealed)
	}
	return json.Marshal(m)
}

func lookup(m map[string]any, path []string) any {
	var cur any = m
	for _, p := range path {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = obj[p]
	}
	return cur
}

// parent is the object that holds the last segment of path, if there is one.
func parent(m map[string]any, path []string) (map[string]any, bool) {
	for _, p := range path[:len(path)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			return nil, false
		}
		m = next
	}
	return m, true
}

func set(m map[string]any, path []string, v any) {
	if p, ok := parent(m, path); ok {
		p[path[len(path)-1]] = v
	}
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
