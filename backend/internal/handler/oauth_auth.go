// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/service"
)

type OAuthAuthHandler struct {
	oauthService *service.OAuthService
	logger       *zap.Logger
}

func NewOAuthAuthHandler(oauthService *service.OAuthService, logger *zap.Logger) *OAuthAuthHandler {
	return &OAuthAuthHandler{oauthService: oauthService, logger: logger}
}

func (h *OAuthAuthHandler) ListEnabled(c *gin.Context) {
	providers, err := h.oauthService.GetEnabledProviders(c.Request.Context())
	if err != nil {
		signInFailed(c, h.logger, err, http.StatusInternalServerError, "")
		return
	}
	if providers == nil {
		providers = []model.PublicOAuthProvider{}
	}
	c.JSON(http.StatusOK, model.NewDataResponse(providers))
}

func (h *OAuthAuthHandler) Authorize(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	providerSlug := c.Param("provider")
	redirectURI := c.Query("redirect_uri")
	if redirectURI == "" {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "redirect_uri is required"))
		return
	}

	attempt, err := h.oauthService.GetAuthorizeURL(c.Request.Context(), providerSlug, redirectURI)
	if err != nil {
		signInFailed(c, h.logger, err, http.StatusBadRequest, providerSlug)
		return
	}

	// The browser keeps the binding and sends it back with the callback; the
	// state goes to the provider and returns in the callback URL.
	c.JSON(http.StatusOK, model.NewDataResponse(attempt))
}

// Link starts, for the signed-in user who confirms the account's password,
// an attempt that links the identity the provider returns to the account.
func (h *OAuthAuthHandler) Link(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	userID, ok := middleware.GetUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, model.NewErrorResponse("UNAUTHORIZED", "Invalid user"))
		return
	}
	var req struct {
		RedirectURI string `json:"redirect_uri" binding:"required"`
		Password    string `json:"password" binding:"required"`
		TOTPCode    string `json:"totp_code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid request body"))
		return
	}

	providerSlug := c.Param("provider")
	attempt, err := h.oauthService.StartLink(c.Request.Context(), userID, providerSlug, req.RedirectURI, req.Password, req.TOTPCode)
	if err != nil {
		// A wrong password or code is refused like a sign-in; an unknown
		// provider or return address is a bad request.
		refused := http.StatusUnauthorized
		if errors.Is(err, service.ErrProviderUnavailable) || errors.Is(err, service.ErrRedirectNotAllowed) {
			refused = http.StatusBadRequest
		}
		signInFailed(c, h.logger, err, refused, providerSlug)
		return
	}
	c.JSON(http.StatusOK, model.NewDataResponse(attempt))
}

func (h *OAuthAuthHandler) Callback(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	providerSlug := c.Param("provider")

	var req struct {
		Code        string `json:"code" binding:"required"`
		State       string `json:"state" binding:"required"`
		Binding     string `json:"binding" binding:"required"`
		RedirectURI string `json:"redirect_uri" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid request body"))
		return
	}

	resp, err := h.oauthService.HandleCallback(c.Request.Context(), providerSlug, req.Code, req.State, req.Binding, req.RedirectURI)
	if err != nil {
		signInFailed(c, h.logger, err, http.StatusUnauthorized, providerSlug)
		return
	}

	c.JSON(http.StatusOK, model.NewDataResponse(resp))
}
