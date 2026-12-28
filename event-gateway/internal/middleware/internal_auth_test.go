// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestInternalAuth(t *testing.T) {
	token := strings.Repeat("t", 32)
	h := InternalAuth(token, zap.NewNop())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the token reached the handler")
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	for name, tc := range map[string]struct {
		auth string
		want int
	}{
		"bearer":            {"Bearer " + token, http.StatusNoContent},
		"scheme any case":   {"bearer " + token, http.StatusNoContent},
		"missing":           {"", http.StatusUnauthorized},
		"wrong token":       {"Bearer " + strings.Repeat("x", 32), http.StatusUnauthorized},
		"token prefix":      {"Bearer " + token[:31], http.StatusUnauthorized},
		"token and more":    {"Bearer " + token + "x", http.StatusUnauthorized},
		"other scheme":      {"Basic " + token, http.StatusUnauthorized},
		"bare token":        {token, http.StatusUnauthorized},
		"scheme only":       {"Bearer", http.StatusUnauthorized},
		"empty bearer":      {"Bearer ", http.StatusUnauthorized},
		"double space":      {"Bearer  " + token, http.StatusUnauthorized},
		"gateway key value": {"Bearer " + strings.Repeat("k", 32), http.StatusUnauthorized},
	} {
		req := httptest.NewRequest(http.MethodGet, "/internal/metrics", nil)
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("%s: %d, want %d", name, w.Code, tc.want)
		}
		if tc.want == http.StatusUnauthorized {
			if got := w.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Errorf("%s: WWW-Authenticate %q", name, got)
			}
			if strings.Contains(w.Body.String(), token) {
				t.Errorf("%s: the answer shows the token", name)
			}
		}
	}
}

// Without a token configured, nothing gets through.
func TestInternalAuthWithoutAToken(t *testing.T) {
	h := InternalAuth("", zap.NewNop())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("reached the handler")
	}))
	for _, auth := range []string{"", "Bearer ", "Bearer"} {
		req := httptest.NewRequest(http.MethodGet, "/internal/metrics", nil)
		req.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%q: %d", auth, w.Code)
		}
	}
}
