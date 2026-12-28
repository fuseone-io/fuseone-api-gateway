// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
)

func TestGatewayKeyFromTheEnvironment(t *testing.T) {
	t.Setenv("FUSEONE_EVENT_GATEWAY_KEY", strings.Repeat("k", 32))
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.GatewayKey != strings.Repeat("k", 32) {
		t.Fatalf("gateway key %q", cfg.Server.GatewayKey)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid key refused: %v", err)
	}
}

func TestValidateRequiresAStrongGatewayKey(t *testing.T) {
	for name, key := range map[string]string{
		"missing":    "",
		"short":      strings.Repeat("k", 31),
		"whitespace": " " + strings.Repeat("k", 32),
	} {
		cfg := Config{Server: ServerConfig{GatewayKey: key}}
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
