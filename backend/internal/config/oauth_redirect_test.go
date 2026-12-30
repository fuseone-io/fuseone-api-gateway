// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"slices"
	"strings"
	"testing"
)

func TestOAuthRedirectURIs(t *testing.T) {
	t.Setenv("JWT_SECRET", strings.Repeat("a", 64))
	t.Setenv("FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN", strings.Repeat("b", 64))

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	// Without a list, no OAuth sign-in can start.
	if len(cfg.Auth.OAuthRedirectURIs) != 0 {
		t.Errorf("default %q", cfg.Auth.OAuthRedirectURIs)
	}

	t.Setenv("OAUTH_REDIRECT_URIS", "https://console.example.test/login/oauth/callback,https://other.example.test/login/oauth/callback")
	if cfg, err = Load(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"https://console.example.test/login/oauth/callback", "https://other.example.test/login/oauth/callback"}; !slices.Equal(cfg.Auth.OAuthRedirectURIs, want) {
		t.Errorf("from the environment %q", cfg.Auth.OAuthRedirectURIs)
	}
}
