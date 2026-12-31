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
	"github.com/fuseone/api-gateway/internal/service"
)

type AuthHandler struct {
	authService *service.AuthService
	userRepo    *repository.UserRepository
	audit       *middleware.AuditLogger
	logger      *zap.Logger
}

func NewAuthHandler(authService *service.AuthService, userRepo *repository.UserRepository, audit *middleware.AuditLogger, logger *zap.Logger) *AuthHandler {
	return &AuthHandler{authService: authService, userRepo: userRepo, audit: audit, logger: logger}
}

func (h *AuthHandler) Login(c *gin.Context) {
	var req service.LoginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid request body"))
		return
	}

	resp, err := h.authService.Login(c.Request.Context(), req)
	if err != nil {
		signInFailed(c, h.logger, err, http.StatusUnauthorized, "")
		return
	}

	c.JSON(http.StatusOK, model.NewDataResponse(resp))
}

func (h *AuthHandler) Refresh(c *gin.Context) {
	var req struct {
		RefreshToken string `json:"refresh_token" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid request body"))
		return
	}

	resp, err := h.authService.RefreshAccessToken(c.Request.Context(), req.RefreshToken)
	if err != nil {
		signInFailed(c, h.logger, err, http.StatusUnauthorized, "")
		return
	}

	c.JSON(http.StatusOK, model.NewDataResponse(resp))
}

func (h *AuthHandler) Logout(c *gin.Context) {
	var req struct {
		RefreshToken string `json:"refresh_token" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid request body"))
		return
	}

	h.authService.Logout(c.Request.Context(), req.RefreshToken)
	c.JSON(http.StatusOK, model.NewDataResponse(map[string]string{"message": "logged out"}))
}

func (h *AuthHandler) Me(c *gin.Context) {
	userID, ok := middleware.GetUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, model.NewErrorResponse("UNAUTHORIZED", "Invalid user"))
		return
	}

	user, role, err := h.userRepo.GetByIDWithRolePermissions(c.Request.Context(), userID)
	if err != nil {
		h.logger.Error("reading account and role", zap.Error(err))
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL", "Internal error"))
		return
	}
	if user == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "User not found"))
		return
	}

	user.PasswordHash = nil
	user.TOTPSecret = ""

	// The authority of this request is unchanged. Issuance also needs a
	// session and the current issuer role. The transaction checks again.
	perms := middleware.GetPermissions(c)
	if perms == nil {
		perms = []string{}
	}
	grants := []string{}
	if _, token := middleware.GetAPITokenID(c); !token && user.IsActive {
		grants = middleware.EffectivePermissions(perms, role)
	}
	c.JSON(http.StatusOK, model.NewDataResponse(struct {
		*model.User
		Permissions    []string `json:"permissions"`
		APITokenGrants []string `json:"api_token_grants"`
	}{user, perms, grants}))
}
