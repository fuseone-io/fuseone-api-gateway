// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/fuseone/api-gateway/internal/model"
)

func RequirePermission(permission string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if HasPermission(c, permission) {
			c.Next()
			return
		}
		c.AbortWithStatusJSON(http.StatusForbidden,
			model.NewErrorResponse("FORBIDDEN", "Insufficient permissions"))
	}
}

// HasPermission reports whether the request's user holds permission.
func HasPermission(c *gin.Context, permission string) bool {
	for _, p := range GetPermissions(c) {
		if p == "*" || p == permission {
			return true
		}
	}
	return false
}
