// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/service"
)

// PermissionPlanActivation activates plans in an environment, by its
// first adhesion, and sets the environment's offline window. Admin-only
// by default: no system role is granted it.
const PermissionPlanActivation = "plan_activation:write"

// RegisterAdhesionRoutes mounts an API's adhesion to its plans under g
// (/api/v1): the deployment comes from defs, the audit from plans.
func RegisterAdhesionRoutes(g *gin.RouterGroup, defs *ApiDefinitionHandler, plans *PlanHandler) {
	h := adhesionHandler{defs: defs.Versioned(), plans: plans}
	g.GET("/apis/:id/adhesion", middleware.RequirePermission("apis:read"), h.get)
	g.POST("/apis/:id/adhesion", middleware.RequirePermission("apis:write"), h.adhere)
}

type adhesionHandler struct {
	defs  *ApiDefinitionHandler
	plans *PlanHandler
}

type adhesionAnswer struct {
	service.AdhesionState
	Activated bool `json:"activated"`
}

func (h adhesionHandler) get(c *gin.Context) {
	env, ok := planEnvironment(c)
	if !ok {
		return
	}
	id, ok := planPathUUID(c, "id")
	if !ok {
		return
	}
	st, err := h.defs.svc.AdhesionState(c.Request.Context(), id, env)
	if errors.Is(err, service.ErrApiNotFound) {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "API definition not found"))
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL_ERROR", "reading the adhesion failed"))
		return
	}
	c.JSON(http.StatusOK, model.NewDataResponse(st))
}

func (h adhesionHandler) adhere(c *gin.Context) {
	env, ok := planEnvironment(c)
	if !ok {
		return
	}
	id, ok := planPathUUID(c, "id")
	if !ok {
		return
	}
	var body struct {
		Retired *bool `json:"unlisted_nodes_retired"`
		Window  *int  `json:"offline_window_seconds"`
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<16))
	if err == nil {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		err = d.Decode(&body)
	}
	if err != nil {
		planBadRequest(c, "the body is an object with unlisted_nodes_retired and offline_window_seconds")
		return
	}
	act := service.PlansActivation{Allowed: middleware.HasPermission(c, PermissionPlanActivation),
		Confirmed: body.Retired != nil && *body.Retired}
	fields := map[string]any{"environment_id": env, "unlisted_nodes_retired": act.Confirmed}
	if body.Window != nil {
		if *body.Window == 0 {
			planBadRequest(c, "offline_window_seconds: from 300 to 86400")
			return
		}
		act.OfflineWindow = time.Duration(*body.Window) * time.Second
		fields["offline_window_seconds"] = *body.Window
	}
	apiID := id.String()
	by := planActor(c)
	_, activated, err := h.defs.svc.AdhereChecked(c.Request.Context(), id, env, &by, act)
	if err != nil {
		h.plans.refused(c, "api.adhere", "api_definition", &apiID, fields, h.failure(c, err))
		return
	}
	fields["activation"] = activated
	h.plans.logged(c, "api.adhere", "api_definition", apiID, fields)
	if body.Window != nil {
		h.plans.logged(c, "plans.offline_window", "environment", env.String(),
			map[string]any{"offline_window_seconds": *body.Window, "api_id": apiID})
	}
	st, err := h.defs.svc.AdhesionState(c.Request.Context(), id, env)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL_ERROR", "reading the adhesion failed"))
		return
	}
	c.JSON(http.StatusOK, model.NewDataResponse(adhesionAnswer{AdhesionState: st, Activated: activated}))
}

// failure answers a refused adhesion, and says why.
func (h adhesionHandler) failure(c *gin.Context, err error) string {
	var invalid *service.PlanInvalidError
	var notReady *service.GatewaysNotReadyError
	switch {
	case errors.As(err, &invalid):
		return h.plans.planFailure(c, err)
	case errors.Is(err, service.ErrActivationForbidden):
		c.JSON(http.StatusForbidden, model.NewErrorResponse("FORBIDDEN", err.Error()))
		return "activation needs " + PermissionPlanActivation
	case errors.Is(err, service.ErrActivationUnconfirmed):
		c.JSON(http.StatusConflict, model.NewErrorResponse("ACTIVATION_UNCONFIRMED", err.Error()))
		return "activation unconfirmed"
	case errors.As(err, &notReady):
		resp := model.NewErrorResponse("GATEWAYS_NOT_READY", service.ErrGatewaysNotReady.Error())
		resp.Error.Details = notReady.Waiting
		c.JSON(http.StatusConflict, resp)
		return err.Error()
	}
	return h.defs.deployFailure(c, err)
}
