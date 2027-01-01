// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
)

// PlanHandler serves plans and applications under /api/v1.
type PlanHandler struct {
	plans  *service.PlanService
	apis   *repository.ApiDefinitionRepository
	audit  Auditor
	logger *zap.Logger
}

func NewPlanHandler(plans *service.PlanService, apis *repository.ApiDefinitionRepository, audit Auditor,
	logger *zap.Logger) *PlanHandler {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &PlanHandler{plans: plans, apis: apis, audit: audit, logger: logger}
}
