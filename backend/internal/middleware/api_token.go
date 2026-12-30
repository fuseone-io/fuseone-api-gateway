// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
)

const (
	APITokenIDKey   contextKey = "api_token_id"
	APITokenNameKey contextKey = "api_token_name"
)

// TokenAuthenticator finds who an API token acts as: nil when the token
// is not valid now.
type TokenAuthenticator interface {
	AuthenticateToken(ctx context.Context, token, ip string) (*model.APITokenIdentity, error)
}

// RequireAuthOrToken accepts a console session (JWT) or an API token. A
// token acts as its owner, with the permissions both the token and the
// owner's current role grant.
func RequireAuthOrToken(jwtSecret string, tokens TokenAuthenticator, logger *zap.Logger) gin.HandlerFunc {
	session := RequireAuth(jwtSecret)
	return func(c *gin.Context) {
		scheme, credential, _ := strings.Cut(c.GetHeader("Authorization"), " ")
		if !strings.EqualFold(scheme, "bearer") || !strings.HasPrefix(credential, model.APITokenPrefix) {
			session(c)
			return
		}
		id, err := tokens.AuthenticateToken(c.Request.Context(), credential, c.ClientIP())
		if err != nil {
			logger.Error("authenticating an API token", zap.Error(err))
			c.AbortWithStatusJSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL", "Internal error"))
			return
		}
		if id == nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, model.NewErrorResponse("UNAUTHORIZED", "Invalid or expired token"))
			return
		}
		c.Set(string(UserIDKey), id.UserID)
		c.Set(string(UserNameKey), id.Username)
		c.Set(string(RoleKey), id.Role)
		c.Set(string(PermsKey), EffectivePermissions(id.TokenPermissions, id.RolePermissions))
		c.Set(string(APITokenIDKey), id.TokenID)
		c.Set(string(APITokenNameKey), id.TokenName)
		c.Next()
	}
}

// EffectivePermissions is what both a token and its owner's role grant.
// The wildcard on one side yields the other side's permissions.
func EffectivePermissions(token, role []string) []string {
	holds := func(set []string, p string) bool {
		for _, q := range set {
			if q == "*" || q == p {
				return true
			}
		}
		return false
	}
	from, within := token, role
	if holds(token, "*") {
		from, within = role, token
	}
	out := []string{}
	for _, p := range from {
		if holds(within, p) {
			out = append(out, p)
		}
	}
	return out
}

// RequireSession refuses requests made with an API token: managing tokens
// and one's own account needs a person's session.
func RequireSession() gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := GetAPITokenID(c); ok {
			c.AbortWithStatusJSON(http.StatusForbidden,
				model.NewErrorResponse("FORBIDDEN", "Not allowed with an API token"))
			return
		}
		c.Next()
	}
}

// GetAPITokenID is the API token the request came with, if any.
func GetAPITokenID(c *gin.Context) (uuid.UUID, bool) {
	val, ok := c.Get(string(APITokenIDKey))
	if !ok {
		return uuid.UUID{}, false
	}
	id, ok := val.(uuid.UUID)
	return id, ok
}

// GetAPITokenName is the name of the API token the request came with.
func GetAPITokenName(c *gin.Context) string {
	val, _ := c.Get(string(APITokenNameKey))
	s, _ := val.(string)
	return s
}
