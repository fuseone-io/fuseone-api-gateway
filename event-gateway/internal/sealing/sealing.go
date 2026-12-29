// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Package sealing opens the secrets the backend seals in Postgres (broker
// credentials and webhook signing secrets) with GATEWAY_CONFIG_KEY. It
// derives the key as the backend's package of the same name does.
package sealing

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// Prefix marks a sealed value.
const Prefix = "$sealed:v1:"

// Sealer opens values sealed with AES-256-GCM.
type Sealer struct{ aead cipher.AEAD }

// New derives the key from the passphrase.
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

// Open returns the value sealed as Prefix + base64(nonce + ciphertext).
func (s *Sealer) Open(sealed string) (string, error) {
	b64, ok := strings.CutPrefix(sealed, Prefix)
	if !ok {
		return "", errors.New("not a sealed value")
	}
	data, err := base64.StdEncoding.DecodeString(b64)
	n := s.aead.NonceSize()
	if err != nil || len(data) < n {
		return "", errors.New("malformed sealed value")
	}
	plain, err := s.aead.Open(nil, data[:n], data[n:], nil)
	if err != nil {
		return "", errors.New("cannot open the sealed value (wrong GATEWAY_CONFIG_KEY?)")
	}
	return string(plain), nil
}

// IsSealed reports whether v was sealed.
func IsSealed(v string) bool { return strings.HasPrefix(v, Prefix) }
