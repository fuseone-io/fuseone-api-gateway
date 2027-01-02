// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/service"
)

// APISIXResourceHandler provides generic CRUD for any APISIX resource type
type APISIXResourceHandler struct {
	registry     *service.APISIXClientRegistry
	audit        Auditor
	resourceName string // e.g., "routes", "services", "upstreams"
	// versioned: the answers of the versioned API (see Versioned).
	versioned bool
	logger    *zap.Logger
}

func NewAPISIXResourceHandler(registry *service.APISIXClientRegistry, audit Auditor, resourceName string) *APISIXResourceHandler {
	return &APISIXResourceHandler{
		registry:     registry,
		audit:        audit,
		resourceName: resourceName,
	}
}

// Versioned is h as the versioned API serves it: a refusal of the gateway
// (a resource it does not have, a body it does not take) is the client's
// error, with its status, and an environment that does not exist is not
// found. Anything else is the server's failure, logged, which /api/v1
// answers without its detail.
func (h *APISIXResourceHandler) Versioned(logger *zap.Logger) *APISIXResourceHandler {
	v := *h
	v.versioned, v.logger = true, logger
	return &v
}

// refusalCodes name the gateway's refusals by status.
var refusalCodes = map[int]string{
	http.StatusBadRequest: "INVALID_RESOURCE",
	http.StatusNotFound:   "NOT_FOUND",
	http.StatusConflict:   "CONFLICT",
}

// Gin has decoded the path segment. Escape it once when building the
// internal URL, keeping the original identifier for audit records.
func (h *APISIXResourceHandler) clientID(id string) string {
	if h.versioned {
		return url.PathEscape(id)
	}
	return id
}

// Reject POST identifiers that a single /{id} segment cannot address.
// The store chooses a consumer's username and other resources' optional id.
func (h *APISIXResourceHandler) addressable(body []byte) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return true // The store reports invalid bodies through the usual audit path.
	}
	field := "id"
	if h.resourceName == "consumers" {
		field = "username"
	}
	raw, ok := fields[field]
	if !ok {
		return true
	}
	var id string
	return json.Unmarshal(raw, &id) != nil || !strings.Contains(id, "/")
}

// failed answers an error of the environment's client (ENVIRONMENT_ERROR)
// or of the gateway (APISIX_ERROR).
func (h *APISIXResourceHandler) failed(c *gin.Context, code string, err error) {
	// A write refused to keep an API's plans in force: a conflict, with
	// the store's code, on either API.
	var conflict *service.GatewayError
	if errors.As(err, &conflict) && conflict.Status == http.StatusConflict && conflict.Code != "" {
		resp := model.NewErrorResponse(conflict.Code, conflict.Message)
		resp.Error.Details = conflict.Details
		c.JSON(http.StatusConflict, resp)
		return
	}
	if !h.versioned {
		c.JSON(http.StatusBadGateway, model.NewErrorResponse(code, err.Error()))
		return
	}
	var refused *service.GatewayError
	switch {
	case errors.Is(err, service.ErrEnvironmentNotFound):
		c.JSON(http.StatusNotFound, model.NewErrorResponse("ENVIRONMENT_NOT_FOUND", "environment not found"))
	case errors.As(err, &refused) && refused.Status >= 400 && refused.Status < 500:
		name, ok := refusalCodes[refused.Status]
		if !ok {
			name = "REFUSED"
		}
		c.JSON(refused.Status, model.NewErrorResponse(name, refused.Message))
	default:
		if h.logger != nil {
			h.logger.Error("gateway resource request failed", zap.String("resource", h.resourceName), zap.Error(err))
		}
		c.JSON(http.StatusBadGateway, model.NewErrorResponse(code, err.Error()))
	}
}

func (h *APISIXResourceHandler) List(c *gin.Context) {
	client, err := h.registry.GetClient(c.Request.Context(), middleware.GetEnvironmentID(c))
	if err != nil {
		h.failed(c, "ENVIRONMENT_ERROR", err)
		return
	}

	result, err := client.List(c.Request.Context(), h.resourceName)
	if err != nil {
		h.failed(c, "APISIX_ERROR", err)
		return
	}

	c.JSON(http.StatusOK, model.NewDataResponse(result))
}

func (h *APISIXResourceHandler) Get(c *gin.Context) {
	client, err := h.registry.GetClient(c.Request.Context(), middleware.GetEnvironmentID(c))
	if err != nil {
		h.failed(c, "ENVIRONMENT_ERROR", err)
		return
	}

	id := c.Param("id")

	result, err := client.Get(c.Request.Context(), h.resourceName, h.clientID(id))
	if err != nil {
		h.failed(c, "APISIX_ERROR", err)
		return
	}

	c.JSON(http.StatusOK, model.NewDataResponse(json.RawMessage(result)))
}

func (h *APISIXResourceHandler) Create(c *gin.Context) {
	client, err := h.registry.GetClient(c.Request.Context(), middleware.GetEnvironmentID(c))
	if err != nil {
		h.failed(c, "ENVIRONMENT_ERROR", err)
		return
	}

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid request body"))
		return
	}

	if h.versioned && !h.addressable(body) {
		const reason = "Resource ID must fit one path segment without a slash"
		h.audit.LogError(c, "CREATE", h.resourceName, nil, auditSummary(body), reason)
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_RESOURCE", reason))
		return
	}
	result, err := client.Create(c.Request.Context(), h.resourceName, body)
	if err != nil {
		h.audit.LogError(c, "CREATE", h.resourceName, nil, auditSummary(body), auditError(err))
		h.failed(c, "APISIX_ERROR", err)
		return
	}

	h.audit.LogSuccess(c, "CREATE", h.resourceName, nil, auditSummary(body))
	c.JSON(http.StatusCreated, model.NewDataResponse(json.RawMessage(result)))
}

func (h *APISIXResourceHandler) Update(c *gin.Context) {
	client, err := h.registry.GetClient(c.Request.Context(), middleware.GetEnvironmentID(c))
	if err != nil {
		h.failed(c, "ENVIRONMENT_ERROR", err)
		return
	}

	id := c.Param("id")
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid request body"))
		return
	}

	result, changed, err := client.WriteResource(c.Request.Context(), http.MethodPut, h.resourceName, h.clientID(id), body)
	if err != nil {
		h.audit.LogError(c, "UPDATE", h.resourceName, &id, auditSummary(body), auditError(err))
		h.failed(c, "APISIX_ERROR", err)
		return
	}

	if changed {
		h.audit.LogSuccess(c, "UPDATE", h.resourceName, &id, auditSummary(body))
	}
	c.JSON(http.StatusOK, model.NewDataResponse(json.RawMessage(result)))
}

func (h *APISIXResourceHandler) Patch(c *gin.Context) {
	client, err := h.registry.GetClient(c.Request.Context(), middleware.GetEnvironmentID(c))
	if err != nil {
		h.failed(c, "ENVIRONMENT_ERROR", err)
		return
	}

	id := c.Param("id")
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid request body"))
		return
	}

	result, changed, err := client.WriteResource(c.Request.Context(), http.MethodPatch, h.resourceName, h.clientID(id), body)
	if err != nil {
		h.audit.LogError(c, "UPDATE", h.resourceName, &id, auditSummary(body), auditError(err))
		h.failed(c, "APISIX_ERROR", err)
		return
	}

	if changed {
		h.audit.LogSuccess(c, "UPDATE", h.resourceName, &id, auditSummary(body))
	}
	c.JSON(http.StatusOK, model.NewDataResponse(json.RawMessage(result)))
}

func (h *APISIXResourceHandler) Delete(c *gin.Context) {
	client, err := h.registry.GetClient(c.Request.Context(), middleware.GetEnvironmentID(c))
	if err != nil {
		h.failed(c, "ENVIRONMENT_ERROR", err)
		return
	}

	id := c.Param("id")

	if err := client.Delete(c.Request.Context(), h.resourceName, h.clientID(id)); err != nil {
		h.audit.LogError(c, "DELETE", h.resourceName, &id, "", auditError(err))
		h.failed(c, "APISIX_ERROR", err)
		return
	}

	h.audit.LogSuccess(c, "DELETE", h.resourceName, &id, "")
	c.JSON(http.StatusOK, model.NewDataResponse(map[string]string{"message": "deleted"}))
}
