// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
)

var testToken = strings.Repeat("t", 32)

func TestGatewayKeyFromTheEnvironment(t *testing.T) {
	t.Setenv("FUSEONE_EVENT_GATEWAY_KEY", strings.Repeat("k", 32))
	t.Setenv("FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN", testToken)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.GatewayKey != strings.Repeat("k", 32) {
		t.Fatalf("gateway key %q", cfg.Server.GatewayKey)
	}
	if cfg.Server.InternalToken != testToken {
		t.Fatalf("internal token %q", cfg.Server.InternalToken)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid key refused: %v", err)
	}
}

func TestValidateRequiresAStrongGatewayKey(t *testing.T) {
	for name, key := range map[string]string{
		"missing":     "",
		"short":       strings.Repeat("k", 31),
		"whitespace":  " " + strings.Repeat("k", 32),
		"trailing":    strings.Repeat("k", 32) + " ",
		"short UTF-8": strings.Repeat("é", 31),
		"line break":  strings.Repeat("k", 32) + "\nnext",
	} {
		cfg := Config{Server: ServerConfig{GatewayKey: key, InternalToken: testToken, WebSocketMaxMessageBytes: DefaultWebSocketMaxMessageBytes}}
		err := cfg.Validate()
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), "FUSEONE_EVENT_GATEWAY_KEY") {
			t.Errorf("%s: %v does not name the variable", name, err)
		}
		if key != "" && strings.Contains(err.Error(), key) {
			t.Errorf("%s: the error shows the key", name)
		}
	}
}

func TestGatewayKeyCountsCharacters(t *testing.T) {
	cfg := Config{Server: ServerConfig{GatewayKey: strings.Repeat("é", 32), InternalToken: testToken, WebSocketMaxMessageBytes: DefaultWebSocketMaxMessageBytes}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid 32-character key refused: %v", err)
	}
}

// The backend sends the internal token to the operational endpoints. It
// follows the gateway key's rules and must differ from it: fuseone-gw holds
// the key, and must not reach those endpoints with it.
func TestValidateRequiresAStrongInternalToken(t *testing.T) {
	key := strings.Repeat("k", 32)
	for name, token := range map[string]string{
		"missing":         "",
		"short":           strings.Repeat("t", 31),
		"whitespace":      " " + testToken,
		"short UTF-8":     strings.Repeat("é", 31),
		"line break":      testToken + "\nnext",
		"the gateway key": key,
	} {
		cfg := Config{Server: ServerConfig{GatewayKey: key, InternalToken: token, WebSocketMaxMessageBytes: DefaultWebSocketMaxMessageBytes}}
		err := cfg.Validate()
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), "FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN") {
			t.Errorf("%s: %v does not name the variable", name, err)
		}
		if token != "" && strings.Contains(err.Error(), token) {
			t.Errorf("%s: the error shows the token", name)
		}
	}
}

func TestWebSocketFrameLimit(t *testing.T) {
	t.Setenv("FUSEONE_EVENT_GATEWAY_KEY", strings.Repeat("k", 32))
	t.Setenv("FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN", testToken)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.WebSocketMaxMessageBytes != 1<<20 {
		t.Fatalf("default %d", cfg.Server.WebSocketMaxMessageBytes)
	}
	t.Setenv("WEBSOCKET_MAX_MESSAGE_BYTES", "65536")
	if cfg, err = Load(); err != nil {
		t.Fatal(err)
	}
	if cfg.Server.WebSocketMaxMessageBytes != 65536 {
		t.Fatalf("from the environment %d", cfg.Server.WebSocketMaxMessageBytes)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{0, -1, 1023, 64<<20 + 1} {
		cfg.Server.WebSocketMaxMessageBytes = n
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "WEBSOCKET_MAX_MESSAGE_BYTES") {
			t.Errorf("%d: %v", n, err)
		}
	}
	for _, n := range []int{1024, 64 << 20} {
		cfg.Server.WebSocketMaxMessageBytes = n
		if err := cfg.Validate(); err != nil {
			t.Errorf("%d: %v", n, err)
		}
	}
}
