// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Package apiv1 serves /api/v1. Stub: replaced by the implementation.
package apiv1

import (
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/handler"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
)

// Deps are what /api/v1 serves from.
type Deps struct {
	Auth     *handler.AuthHandler
	Tokens   *handler.APITokenHandler
	APIs     *handler.ApiDefinitionHandler
	Envs     repository.EnvironmentQuerier
	Registry *service.APISIXClientRegistry
	Audit    handler.Auditor
	Logger   *zap.Logger
}

// Mount serves /api/v1 on r: the contract, then the routes behind auth.
func Mount(r *gin.Engine, auth gin.HandlerFunc, d Deps) {}

// HideServerErrors answers a server failure with its status and a generic
// error alone. Stub.
func HideServerErrors(logger *zap.Logger) gin.HandlerFunc { return func(c *gin.Context) { c.Next() } }
