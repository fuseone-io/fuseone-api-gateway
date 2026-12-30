// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"context"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
)

// TokenAuthenticator finds who an API token acts as. Not implemented yet.
type TokenAuthenticator interface {
	AuthenticateToken(ctx context.Context, token, ip string) (*model.APITokenIdentity, error)
}

// RequireAuthOrToken accepts console sessions only, for now.
func RequireAuthOrToken(jwtSecret string, tokens TokenAuthenticator, logger *zap.Logger) gin.HandlerFunc {
	return RequireAuth(jwtSecret)
}

func EffectivePermissions(token, role []string) []string { return nil }

func RequireSession() gin.HandlerFunc { return func(c *gin.Context) { c.Next() } }

func GetAPITokenID(c *gin.Context) (uuid.UUID, bool) { return uuid.UUID{}, false }
