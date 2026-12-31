// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
)

func TestEffectivePermissions(t *testing.T) {
	for _, c := range []struct {
		token, role []string
		want        string
	}{
		{[]string{"routes:read"}, []string{"routes:read", "routes:write"}, "[routes:read]"},
		{[]string{"routes:read", "users:read"}, []string{"routes:read"}, "[routes:read]"},
		{[]string{"routes:read"}, []string{"*"}, "[routes:read]"},
		{[]string{"*"}, []string{"routes:read", "users:read"}, "[routes:read users:read]"},
		{[]string{"*"}, []string{"*"}, "[*]"},
		{[]string{"routes:read"}, []string{}, "[]"},
		{[]string{"*"}, nil, "[]"},
	} {
		if got := fmt.Sprint(EffectivePermissions(c.token, c.role)); got != c.want {
			t.Errorf("token %v role %v: %s, want %s", c.token, c.role, got, c.want)
		}
	}
}

type everyToken struct{}

func (everyToken) AuthenticateToken(context.Context, string, string) (*model.APITokenIdentity, error) {
	return &model.APITokenIdentity{TokenPermissions: []string{"*"}, RolePermissions: []string{"*"}}, nil
}

// The developer portal keeps its JWT-only authentication: an API token is
// not a portal session.
func TestPortalAuthenticationRefusesAPITokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/portal", RequireAuth("secret"), func(c *gin.Context) { c.Status(http.StatusOK) })
	r.GET("/admin", RequireAuthOrToken("secret", everyToken{}, zap.NewNop()), func(c *gin.Context) { c.Status(http.StatusOK) })
	for path, want := range map[string]int{"/portal": http.StatusUnauthorized, "/admin": http.StatusOK} {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer fogw_anything")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s: %d, want %d", path, w.Code, want)
		}
	}
}
