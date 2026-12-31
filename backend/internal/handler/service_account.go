// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
)

// ServiceAccountHandler manages service accounts and their tokens.
type ServiceAccountHandler struct {
	accounts *repository.ServiceAccountRepository
	tokens   *repository.APITokenRepository
	auditor  Auditor
	logger   *zap.Logger
}

func NewServiceAccountHandler(accounts *repository.ServiceAccountRepository, tokens *repository.APITokenRepository,
	auditor Auditor, logger *zap.Logger) *ServiceAccountHandler {
	return &ServiceAccountHandler{accounts: accounts, tokens: tokens, auditor: auditor, logger: logger}
}

// RegisterServiceAccountRoutes serves /service-accounts on g.
func RegisterServiceAccountRoutes(g *gin.RouterGroup, h *ServiceAccountHandler) {}
