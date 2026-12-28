// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"go.uber.org/zap"
)

// InternalAuth guards the operational endpoints (/internal/*): it takes
// only requests with `Authorization: Bearer <token>`, the token the backend
// shares with the Event Gateway. Without a token, it refuses every request.
func InternalAuth(token string, logger *zap.Logger) func(http.Handler) http.Handler {
	want := sha256.Sum256([]byte(token))
	configured := token != ""
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got, ok := bearer(r.Header.Get("Authorization"))
			sum := sha256.Sum256([]byte(got))
			// Compare digests: the time does not depend on the token's length.
			if !configured || subtle.ConstantTimeCompare(sum[:], want[:]) != 1 || !ok {
				logger.Warn("operational request without a valid token refused",
					zap.String("path", r.URL.Path), zap.String("remote", r.RemoteAddr))
				w.Header().Set("WWW-Authenticate", "Bearer")
				WriteError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			r.Header.Del("Authorization")
			next.ServeHTTP(w, r)
		})
	}
}

// bearer returns the credentials of a Bearer authorization: the scheme in
// any case, one space, then a non-empty token.
func bearer(auth string) (string, bool) {
	scheme, token, found := strings.Cut(auth, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", false
	}
	return token, true
}
