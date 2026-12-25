// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/service"
)

type UpstreamHealthHandler struct {
	registry *service.APISIXClientRegistry
	apiDefs  ApiDefReader
}

func NewUpstreamHealthHandler(registry *service.APISIXClientRegistry, apiDefs ApiDefReader) *UpstreamHealthHandler {
	return &UpstreamHealthHandler{registry: registry, apiDefs: apiDefs}
}

func (h *UpstreamHealthHandler) GetHealth(c *gin.Context) {
	client, err := h.registry.GetClient(c.Request.Context(), middleware.GetEnvironmentID(c))
	if err != nil {
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("ENVIRONMENT_ERROR", err.Error()))
		return
	}

	body, err := client.GetUpstreamHealth(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("CONTROL_API_ERROR", err.Error()))
		return
	}

	var result json.RawMessage
	if err := json.Unmarshal(body, &result); err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("PARSE_ERROR", "failed to parse health check response"))
		return
	}

	c.JSON(http.StatusOK, model.NewDataResponse(result))
}

// GetHealthForAPI handles GET /api/apis/:id/health.
// Returns upstream health checkers filtered to the API's service and routes.
func (h *UpstreamHealthHandler) GetHealthForAPI(c *gin.Context) {
	apiIDStr := c.Param("id")
	apiID, err := uuid.Parse(apiIDStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_ID", "invalid API ID"))
		return
	}

	apiDef, err := h.apiDefs.GetByID(c.Request.Context(), apiID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DB_ERROR", err.Error()))
		return
	}
	if apiDef == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "API not found"))
		return
	}

	// The API's resources, by type and id: its service, its routes, and the
	// upstreams they name (checkers are /apisix/{type}/{id})
	var services, routes []string
	if apiDef.APISIXServiceID != nil && *apiDef.APISIXServiceID != "" {
		services = append(services, *apiDef.APISIXServiceID)
	}
	if apiDef.APISIXRouteIDs != nil {
		_ = json.Unmarshal(apiDef.APISIXRouteIDs, &routes)
	}
	if len(services) == 0 && len(routes) == 0 {
		c.JSON(http.StatusOK, model.NewDataResponse([]interface{}{}))
		return
	}

	ctx := c.Request.Context()
	client, err := h.registry.GetClient(ctx, middleware.GetEnvironmentID(c))
	if err != nil {
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("ENVIRONMENT_ERROR", err.Error()))
		return
	}

	names := make(map[string]bool)
	for kind, ids := range map[string][]string{"services": services, "routes": routes} {
		for _, id := range ids {
			names["/apisix/"+kind+"/"+id] = true
			if up := upstreamIDOf(ctx, client, kind, id); up != "" {
				names["/apisix/upstreams/"+up] = true
			}
		}
	}

	body, err := client.GetUpstreamHealth(ctx)
	if err != nil {
		c.JSON(http.StatusBadGateway, model.NewErrorResponse("CONTROL_API_ERROR", err.Error()))
		return
	}

	// Parse health checker array and filter
	var checkers []json.RawMessage
	if err := json.Unmarshal(body, &checkers); err != nil {
		// Might be an empty object or error response
		c.JSON(http.StatusOK, model.NewDataResponse([]interface{}{}))
		return
	}

	var filtered []json.RawMessage
	for _, raw := range checkers {
		var checker struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &checker); err != nil {
			continue
		}
		if names[checker.Name] {
			filtered = append(filtered, raw)
		}
	}

	if filtered == nil {
		filtered = []json.RawMessage{}
	}
	c.JSON(http.StatusOK, model.NewDataResponse(filtered))
}

// upstreamIDOf is the upstream_id a service or route names, "" when it
// names none or cannot be read (its checker then is its own).
func upstreamIDOf(ctx context.Context, client *service.APISIXClient, kind, id string) string {
	raw, err := client.Get(ctx, kind, id)
	if err != nil {
		return ""
	}
	return upstreamIDIn(raw)
}

// upstreamIDIn is the upstream_id of a service or route as the Admin API
// answers it (in value, or the object itself), a string or a number.
func upstreamIDIn(raw []byte) string {
	var r struct {
		UpstreamID json.RawMessage `json:"upstream_id"`
		Value      struct {
			UpstreamID json.RawMessage `json:"upstream_id"`
		} `json:"value"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return ""
	}
	if id := idText(r.Value.UpstreamID); id != "" {
		return id
	}
	return idText(r.UpstreamID)
}

// idText is an id given as a JSON string or number, "" otherwise.
func idText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}
