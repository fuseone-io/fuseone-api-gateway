// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/service"
)

// signInRefusals are answered with their own text: the console and the
// portal show them, and they say nothing the caller may not know.
var signInRefusals = []error{
	service.ErrInvalidCredentials,
	service.ErrAccountDisabled,
	service.ErrTOTPRequired,
	service.ErrInvalidTOTP,
	service.ErrInvalidRefreshToken,
	service.ErrProviderUnavailable,
	service.ErrLinkedUserUnavailable,
	service.ErrRedirectNotAllowed,
	service.ErrInvalidAttempt,
	service.ErrIdentityLinkedElsewhere,
}

// signInFailed answers a sign-in step that did not succeed. A refusal gets
// the refused status and a stable message; a failure of the identity
// provider or of this server gets a generic message, and its detail goes to
// the log only.
func signInFailed(c *gin.Context, logger *zap.Logger, err error, refused int, provider string) {
	for _, r := range signInRefusals {
		if errors.Is(err, r) {
			c.JSON(refused, model.NewErrorResponse(refusalCode(refused), r.Error()))
			return
		}
	}
	switch {
	case errors.Is(err, service.ErrNoLinkedAccount):
		c.JSON(refused, model.NewErrorResponse(refusalCode(refused),
			fmt.Sprintf("no account linked to this %s identity; contact an administrator", provider)))
	case errors.Is(err, service.ErrProviderRefused):
		logger.Warn("identity provider refused a sign-in", zap.String("provider", provider), zap.Error(err))
		c.JSON(refused, model.NewErrorResponse(refusalCode(refused), service.ErrProviderRefused.Error()))
	case errors.Is(err, service.ErrProviderFailed):
		logger.Error("identity provider failed a sign-in", zap.String("provider", provider), zap.Error(err))
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("IDP_ERROR", service.ErrProviderFailed.Error()))
	default:
		logger.Error("sign-in failed", zap.String("path", c.FullPath()), zap.Error(err))
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL", "internal error"))
	}
}

func refusalCode(status int) string {
	if status == http.StatusBadRequest {
		return "BAD_REQUEST"
	}
	return "UNAUTHORIZED"
}
