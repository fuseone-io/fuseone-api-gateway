// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"

	nats "github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
)

var (
	errNATSCredentials = errors.New("nats_credentials must be the content of a .creds file: the user JWT and the user nkey seed")
	errNATSCredsUser   = errors.New("nats_credentials: the JWT is not the user of the nkey seed")
)

// natsUserCredentials reads a .creds file's content, kept in memory, and
// answers the option that sends its JWT and signs the server's nonce with
// its seed. The errors never show the content.
func natsUserCredentials(content string) (nats.Option, error) {
	data := []byte(strings.ReplaceAll(content, "\r\n", "\n"))
	jwt, err := nkeys.ParseDecoratedJWT(data)
	// Without the decorated blocks ParseDecoratedJWT answers the whole text.
	if err != nil || jwt == strings.TrimSpace(string(data)) {
		return nil, errNATSCredentials
	}
	kp, err := nkeys.ParseDecoratedUserNKey(data)
	if err != nil {
		return nil, errNATSCredentials
	}
	sub := jwtSubject(jwt)
	pub, err := kp.PublicKey()
	switch {
	case sub == "" || err != nil:
		kp.Wipe()
		return nil, errNATSCredentials
	case sub != pub:
		kp.Wipe()
		return nil, errNATSCredsUser
	}
	return nats.UserJWT(
		func() (string, error) { return jwt, nil },
		func(nonce []byte) ([]byte, error) { return kp.Sign(nonce) },
	), nil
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
