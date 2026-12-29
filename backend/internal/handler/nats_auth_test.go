// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/nats-io/nkeys"
)

// newNATSUser makes a user's nkey seed and its .creds file: the user JWT,
// signed by an account, and the seed.
func newNATSUser() (seed, creds string) {
	user, err := nkeys.CreateUser()
	if err != nil {
		panic(err)
	}
	account, err := nkeys.CreateAccount()
	if err != nil {
		panic(err)
	}
	pub, _ := user.PublicKey()
	issuer, _ := account.PublicKey()
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"typ":"JWT","alg":"ed25519-nkey"}`))
	claims, _ := json.Marshal(map[string]any{"sub": pub, "iss": issuer, "name": "app", "nats": map[string]any{"type": "user", "version": 2}})
	unsigned := header + "." + enc.EncodeToString(claims)
	sig, err := account.Sign([]byte(unsigned))
	if err != nil {
		panic(err)
	}
	raw, _ := user.Seed()
	return string(raw), formatNATSCreds(unsigned+"."+enc.EncodeToString(sig), string(raw))
}

// formatNATSCreds writes a .creds file as nsc does.
func formatNATSCreds(jwt, seed string) string {
	return "-----BEGIN NATS USER JWT-----\n" + jwt + "\n------END NATS USER JWT------\n\n" +
		"************************* IMPORTANT *************************\n" +
		"NKEY Seed printed below can be used to sign and prove identity.\n" +
		"NKEYs are sensitive and should be treated as secrets.\n\n" +
		"-----BEGIN USER NKEY SEED-----\n" + seed + "\n------END USER NKEY SEED------\n\n" +
		"*************************************************************\n"
}

// NATS connections take one way to authenticate, in the form the Event
// Gateway uses: a token, a user nkey seed, or a .creds file's content.
func TestNATSConnectionAuth(t *testing.T) {
	r := connectionsRouter(t)
	seed, creds := newNATSUser()
	_, otherCreds := newNATSUser()
	account, _ := nkeys.CreateAccount()
	accountSeed, _ := account.Seed()
	nats := func(extra gin.H) gin.H {
		body := gin.H{"name": "n", "connection_type": "nats", "nats_urls": []string{"nats://n:4222"}}
		for k, v := range extra {
			body[k] = v
		}
		return body
	}

	for name, extra := range map[string]gin.H{
		"token":       {"nats_token": "test-token"},
		"user seed":   {"nats_nkey_seed": seed},
		"credentials": {"nats_credentials": creds},
		// Pasted with Windows line ends, or around other text.
		"credentials, CRLF": {"nats_credentials": strings.ReplaceAll(creds, "\n", "\r\n")},
	} {
		if w := credentialsRequest(t, r, "POST", "/connections", nats(extra)); w.Code != http.StatusCreated {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}

	// The seed of the other user, signed for another subject.
	mixed := strings.Replace(otherCreds, otherCreds[strings.Index(otherCreds, "-----BEGIN USER NKEY SEED-----"):],
		creds[strings.Index(creds, "-----BEGIN USER NKEY SEED-----"):], 1)
	jwtOnly := creds[:strings.Index(creds, "-----BEGIN USER NKEY SEED-----")]
	for name, extra := range map[string]gin.H{
		"a path":                {"nats_credentials": "/etc/nats/app.creds"},
		"the seed alone":        {"nats_credentials": seed},
		"the JWT alone":         {"nats_credentials": jwtOnly},
		"JWT of another user":   {"nats_credentials": mixed},
		"an account seed":       {"nats_nkey_seed": string(accountSeed)},
		"not a seed":            {"nats_nkey_seed": "SUAnot-a-seed"},
		"token and seed":        {"nats_token": "test-token", "nats_nkey_seed": seed},
		"token and credentials": {"nats_token": "test-token", "nats_credentials": creds},
		"seed and credentials":  {"nats_nkey_seed": seed, "nats_credentials": creds},
	} {
		w := credentialsRequest(t, r, "POST", "/connections", nats(extra))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), "SU") || strings.Contains(w.Body.String(), "test-token") {
			t.Errorf("%s: the error shows a secret: %s", name, w.Body)
		}
	}

	// Moving to another method clears the stored one in the same request.
	w := credentialsRequest(t, r, "POST", "/connections", nats(gin.H{"nats_token": "test-token"}))
	path := "/connections/" + decodeConn(t, w.Body.Bytes())["id"].(string)
	if w = credentialsRequest(t, r, "PUT", path, gin.H{"nats_credentials": creds}); w.Code != http.StatusBadRequest {
		t.Fatalf("credentials over a stored token: %d %s", w.Code, w.Body)
	}
	w = credentialsRequest(t, r, "PUT", path, gin.H{"nats_token": "", "nats_credentials": creds})
	if w.Code != http.StatusOK {
		t.Fatalf("switch to credentials: %d %s", w.Code, w.Body)
	}
	flags(t, decodeConn(t, w.Body.Bytes()), map[string]bool{"nats_token_set": false, "nats_credentials_set": true})
}

// A seed pasted with spaces or a line end around it is saved without them:
// the value stored is the one the Event Gateway uses.
func TestNATSUserSeedIsSavedTrimmed(t *testing.T) {
	f := newSecretsFixture(t)
	seed, _ := newNATSUser()
	conn := f.call(t, "POST", "/connections", gin.H{
		"name": "n", "connection_type": "nats", "nats_urls": []string{"nats://n:4222"},
		"nats_nkey_seed": " " + seed + "\r\n",
	}, http.StatusCreated)
	if got, err := f.sealer.Open(f.column(t, "kafka_connections", "nats_nkey_seed", conn["id"].(string))); err != nil || got != seed {
		t.Fatalf("stored %q (%v), want the seed alone", got, err)
	}
}
