// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// APITokenHandler manages API tokens. Not implemented yet.
type APITokenHandler struct{}

func NewAPITokenHandler(tokens *repository.APITokenRepository, users *repository.UserRepository, auditor *middleware.AuditLogger, logger *zap.Logger) *APITokenHandler {
	return &APITokenHandler{}
}

func RegisterAPITokenRoutes(api *gin.RouterGroup, h *APITokenHandler) {
	notYet := func(c *gin.Context) {
		c.JSON(http.StatusNotImplemented, model.NewErrorResponse("NOT_IMPLEMENTED", "API tokens are not implemented"))
	}
	tokens := api.Group("/api-tokens")
	tokens.GET("", notYet)
	tokens.GET("/:id", notYet)
	tokens.POST("", notYet)
	tokens.DELETE("/:id", notYet)
}
