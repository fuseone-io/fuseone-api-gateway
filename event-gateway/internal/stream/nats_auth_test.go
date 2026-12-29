// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nkeys"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/model"
)

// natsUser makes a user's public key, JWT and .creds file, as nsc does.
func natsUser(t *testing.T) (pub, jwt, creds string) {
	t.Helper()
	user, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	account, err := nkeys.CreateAccount()
	if err != nil {
		t.Fatal(err)
	}
	pub, _ = user.PublicKey()
	issuer, _ := account.PublicKey()
	enc := base64.RawURLEncoding
	claims, _ := json.Marshal(map[string]any{"sub": pub, "iss": issuer, "nats": map[string]any{"type": "user", "version": 2}})
	unsigned := enc.EncodeToString([]byte(`{"typ":"JWT","alg":"ed25519-nkey"}`)) + "." + enc.EncodeToString(claims)
	sig, err := account.Sign([]byte(unsigned))
	if err != nil {
		t.Fatal(err)
	}
	jwt = unsigned + "." + enc.EncodeToString(sig)
	seed, _ := user.Seed()
	creds = "-----BEGIN NATS USER JWT-----\n" + jwt + "\n------END NATS USER JWT------\n\n" +
		"************************* IMPORTANT *************************\n" +
		"NKEY Seed printed below can be used to sign and prove identity.\n\n" +
		"-----BEGIN USER NKEY SEED-----\n" + string(seed) + "\n------END USER NKEY SEED------\n"
	return pub, jwt, creds
}

// fakeNATS accepts one client: it sends a nonce and answers the client's
// CONNECT, which it hands over.
func fakeNATS(t *testing.T, nonce string) (string, <-chan map[string]any) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	got := make(chan map[string]any, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = c.Write([]byte(`INFO {"server_id":"fake","version":"2.10.0","proto":1,"max_payload":1048576,"auth_required":true,"nonce":"` + nonce + `"}` + "\r\n"))
		r := bufio.NewReader(c)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			switch {
			case strings.HasPrefix(line, "CONNECT "):
				var connect map[string]any
				_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "CONNECT ")), &connect)
				got <- connect
			case strings.HasPrefix(line, "PING"):
				_, _ = c.Write([]byte("PONG\r\n"))
			}
		}
	}()
	return "nats://" + ln.Addr().String(), got
}

// The credentials are the .creds file's content, used from memory: the
// client sends the user JWT and signs the server's nonce with the seed.
func TestNATSCredentialsFromMemory(t *testing.T) {
	pub, jwt, creds := natsUser(t)
	const nonce = "test-nonce-0123456789"
	url, got := fakeNATS(t, nonce)
	p, err := newNATSProvider(model.StreamConnection{NATSURLs: []string{url}, NATSCredentials: &creds}, zap.NewNop())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer p.Close()

	connect := <-got
	if connect["jwt"] != jwt {
		t.Fatalf("CONNECT jwt = %v", connect["jwt"])
	}
	sig, err := base64.RawURLEncoding.DecodeString(connect["sig"].(string))
	if err != nil {
		t.Fatal(err)
	}
	verifier, _ := nkeys.FromPublicKey(pub)
	if err := verifier.Verify([]byte(nonce), sig); err != nil {
		t.Fatalf("the nonce is not signed by the user: %v", err)
	}
}

// Anything but a .creds file's content is refused before connecting, and
// the error says what is expected without showing the value.
func TestNATSCredentialsRefused(t *testing.T) {
	_, _, creds := natsUser(t)
	_, _, other := natsUser(t)
	seedAt := strings.Index(creds, "-----BEGIN USER NKEY SEED-----")
	for name, value := range map[string]string{
		"a path":         "/etc/nats/app.creds",
		"the JWT alone":  creds[:seedAt],
		"another's seed": other[:strings.Index(other, "-----BEGIN USER NKEY SEED-----")] + creds[seedAt:],
	} {
		v := value
		_, err := newNATSProvider(model.StreamConnection{NATSURLs: []string{"nats://127.0.0.1:1"}, NATSCredentials: &v}, zap.NewNop())
		if err == nil || !strings.Contains(err.Error(), "nats_credentials") {
			t.Errorf("%s: %v", name, err)
		} else if strings.Contains(err.Error(), "SU") || strings.Contains(err.Error(), "/etc/nats") {
			t.Errorf("%s: the error shows the value: %v", name, err)
		}
	}
}

// The backend accepts surrounding whitespace when validating a pasted user seed.
func TestNATSUserSeedWhitespace(t *testing.T) {
	user, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	defer user.Wipe()
	raw, err := user.Seed()
	if err != nil {
		t.Fatal(err)
	}
	seed := " " + string(raw) + "\r\n"
	url, _ := fakeNATS(t, "test-nonce-0123456789")
	p, err := newNATSProvider(model.StreamConnection{NATSURLs: []string{url}, NATSNKeySeed: &seed}, zap.NewNop())
	if err != nil {
		t.Fatal("NATS refused a user seed accepted by the backend")
	}
	defer p.Close()
}
