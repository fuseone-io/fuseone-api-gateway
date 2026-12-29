// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"

	"github.com/nats-io/nkeys"

	"github.com/fuseone/api-gateway/internal/model"
)

var (
	errNATSCredentials = errors.New("nats_credentials must be the content of a .creds file: the user JWT and the user nkey seed")
	errNATSCredsUser   = errors.New("nats_credentials: the JWT is not the user of the nkey seed")
	errNATSUserSeed    = errors.New("nats_nkey_seed must be a user nkey seed")
	errNATSAuthMethods = errors.New("NATS takes one way to authenticate: nats_token, nats_nkey_seed or nats_credentials")
)

// ValidateNATSAuth checks a NATS connection's credentials the way the Event
// Gateway uses them: one of a token, a user nkey seed or a .creds file's
// content. The errors never show a secret.
func ValidateNATSAuth(c *model.KafkaConnection) error {
	set := 0
	for _, v := range []*string{c.NATSToken, c.NATSNKeySeed, c.NATSCredentials} {
		if v != nil && *v != "" {
			set++
		}
	}
	if set > 1 {
		return errNATSAuthMethods
	}
	if c.NATSNKeySeed != nil && *c.NATSNKeySeed != "" {
		kp, err := nkeys.FromSeed([]byte(strings.TrimSpace(*c.NATSNKeySeed)))
		if err != nil {
			return errNATSUserSeed
		}
		defer kp.Wipe()
		if pub, err := kp.PublicKey(); err != nil || !nkeys.IsValidPublicUserKey(pub) {
			return errNATSUserSeed
		}
	}
	if c.NATSCredentials != nil && *c.NATSCredentials != "" {
		_, kp, err := ParseNATSCredentials(*c.NATSCredentials)
		if err != nil {
			return err
		}
		kp.Wipe()
	}
	return nil
}

// ParseNATSCredentials reads a .creds file's content: the user JWT and the
// key pair of its seed. The JWT's subject must be that key pair.
func ParseNATSCredentials(content string) (string, nkeys.KeyPair, error) {
	data := []byte(strings.ReplaceAll(content, "\r\n", "\n"))
	jwt, err := nkeys.ParseDecoratedJWT(data)
	// Without the decorated blocks ParseDecoratedJWT answers the whole text.
	if err != nil || jwt == strings.TrimSpace(string(data)) {
		return "", nil, errNATSCredentials
	}
	kp, err := nkeys.ParseDecoratedUserNKey(data)
	if err != nil {
		return "", nil, errNATSCredentials
	}
	sub := jwtSubject(jwt)
	pub, err := kp.PublicKey()
	switch {
	case sub == "" || err != nil:
		kp.Wipe()
		return "", nil, errNATSCredentials
	case sub != pub:
		kp.Wipe()
		return "", nil, errNATSCredsUser
	}
	return jwt, kp, nil
}

// jwtSubject reads a JWT's subject, without checking its signature: the
// NATS server does.
func jwtSubject(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return ""
	}
	return claims.Sub
}
