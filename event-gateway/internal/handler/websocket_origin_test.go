// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http/httptest"
	"testing"
)

func TestWebSocketPublicOrigin(t *testing.T) {
	const site = "https://events.example.com"
	for _, tc := range []struct {
		name, proto, host, origin string
		want                      bool
	}{
		{"tls termination", "https", "events.example.com", site, true},
		{"different scheme", "https", "events.example.com", "http://events.example.com", false},
		{"default https port", "https", "events.example.com:443", site, true},
		{"default http port", "http", "events.example.com:80", "http://events.example.com", true},
		{"explicit port", "https", "events.example.com:8443", site + ":8443", true},
		{"different port", "https", "events.example.com:8443", site, false},
		{"listed separately", "http", "events.example.com", "https://app.example.com", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "http://"+tc.host+"/topics/open/ws", nil)
			r.Header.Set("X-Forwarded-Proto", tc.proto)
			r.Header.Set("Origin", tc.origin)
			if got := originAllowed(r, []string{"https://app.example.com"}); got != tc.want {
				t.Fatalf("originAllowed = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestWebSocketForwardedOrigin(t *testing.T) {
	r := httptest.NewRequest("GET", "http://event-gateway:8090/topics/open/ws", nil)
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Forwarded-Host", "events.example.com:443")
	r.Header.Set("Origin", "https://events.example.com")
	if !originAllowed(r, nil) {
		t.Fatal("expected public origin behind TLS termination")
	}
	r.Header.Add("Origin", "https://app.example.com")
	if originAllowed(r, nil) {
		t.Fatal("expected a single origin")
	}
}
