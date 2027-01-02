// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
)

type ApiDefinitionHandler struct {
	svc       *service.ApiDefinitionService
	audit     *middleware.AuditLogger
	versioned bool
}

func NewApiDefinitionHandler(svc *service.ApiDefinitionService, audit *middleware.AuditLogger) *ApiDefinitionHandler {
	return &ApiDefinitionHandler{svc: svc, audit: audit}
}

// Versioned keeps the console's binding rules separate from the v1 schema.
func (h *ApiDefinitionHandler) Versioned() *ApiDefinitionHandler {
	if h == nil {
		return nil
	}
	v1 := *h
	v1.versioned = true
	return &v1
}

// An API write in v1 is a single object. Read exact JSON field names and
// keep the definition as raw JSON so numbers retain their original precision.
func (h *ApiDefinitionHandler) bindDefinition(c *gin.Context, req *model.CreateApiDefinitionRequest) error {
	if !h.versioned {
		return c.ShouldBindJSON(req)
	}
	// A slug is named by the path of PUT /apis/by-slug/{slug} only; a body
	// naming one is refused rather than ignored, so a client never believes
	// it set or moved one.
	var slug json.RawMessage
	if err := bindV1Object(c, map[string]any{
		"name": &req.Name, "description": &req.Description, "definition": &req.Definition, "slug": &slug,
	}); err != nil {
		return err
	}
	if slug != nil {
		return errors.New("slug is set by the path of PUT /apis/by-slug/{slug} only")
	}
	if req.Name == "" {
		return errors.New("name must be a non-empty string")
	}
	if len(req.Definition) == 0 || req.Definition[0] != '{' {
		return errors.New("definition must be an object")
	}
	return nil
}

// auditDetails wraps a plain string in JSON so it can be stored in the JSONB `details` column.
func auditDetails(msg string) string {
	if msg == "" {
		return "{}"
	}
	b, _ := json.Marshal(map[string]string{"info": msg})
	return string(b)
}

func (h *ApiDefinitionHandler) List(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "50"))
	search := c.Query("search")
	syncStatus := c.Query("sync_status")
	lifecycleStatus := c.Query("lifecycle_status")
	apiGroupID := c.Query("api_group_id")

	defs, total, err := h.svc.List(c.Request.Context(), page, pageSize, search, syncStatus, lifecycleStatus, apiGroupID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DB_ERROR", err.Error()))
		return
	}
	if defs == nil {
		defs = []model.ApiDefinition{}
	}

	c.JSON(http.StatusOK, model.NewListResponse(defs, total, page, pageSize))
}

func (h *ApiDefinitionHandler) Get(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid ID"))
		return
	}

	def, err := h.svc.Get(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DB_ERROR", err.Error()))
		return
	}
	if def == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "API definition not found"))
		return
	}

	c.JSON(http.StatusOK, model.NewDataResponse(def))
}

func (h *ApiDefinitionHandler) Create(c *gin.Context) {
	var req model.CreateApiDefinitionRequest
	if err := h.bindDefinition(c, &req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}

	userID, _ := middleware.GetUserID(c)
	def, err := h.svc.Create(c.Request.Context(), &req, &userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DB_ERROR", err.Error()))
		return
	}

	h.audit.LogSuccess(c, "CREATE", "api_definition", nil, auditDetails(req.Name))
	c.JSON(http.StatusCreated, model.NewDataResponse(def))
}

func (h *ApiDefinitionHandler) Update(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid ID"))
		return
	}

	var req model.UpdateApiDefinitionRequest
	if err := h.bindDefinition(c, (*model.CreateApiDefinitionRequest)(&req)); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}

	def, changed, err := h.svc.Replace(c.Request.Context(), id, &req)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DB_ERROR", err.Error()))
		return
	}
	if def == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "API definition not found"))
		return
	}

	// What is stored, sent again, is no change to record.
	if changed {
		idStr := id.String()
		h.audit.LogSuccess(c, "UPDATE", "api_definition", &idStr, auditDetails(""))
	}
	c.JSON(http.StatusOK, model.NewDataResponse(def))
}

// apiSlugParam is the request's slug, or false once the refusal is sent.
func apiSlugParam(c *gin.Context) (string, bool) {
	slug := c.Param("slug")
	if !model.ValidApiSlug(slug) {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("INVALID_SLUG",
			"slug must be 1 to 100 lower-case letters, digits or inner hyphens"))
		return "", false
	}
	return slug, true
}

// GetBySlug reads the definition a client named.
func (h *ApiDefinitionHandler) GetBySlug(c *gin.Context) {
	slug, ok := apiSlugParam(c)
	if !ok {
		return
	}
	def, err := h.svc.GetBySlug(c.Request.Context(), slug)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DB_ERROR", err.Error()))
		return
	}
	if def == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "API definition not found"))
		return
	}
	c.JSON(http.StatusOK, model.NewDataResponse(def))
}

// A pipeline can omit route IDs only if each flow has a stable key.
// Keep this condition specific to the new operation.
func stableFlowIDs(raw json.RawMessage) bool {
	var def map[string]json.RawMessage
	if json.Unmarshal(raw, &def) != nil {
		return false
	}
	var flows []map[string]json.RawMessage
	if data, ok := def["flows"]; ok && (string(data) == "null" || json.Unmarshal(data, &flows) != nil) {
		return false
	}
	seen := make(map[string]bool, len(flows))
	for _, flow := range flows {
		var id string
		if json.Unmarshal(flow["id"], &id) != nil || id == "" || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

// UpsertBySlug creates the definition a client names (201), or replaces it
// (200); sent again unchanged, it changes nothing and records nothing.
func (h *ApiDefinitionHandler) UpsertBySlug(c *gin.Context) {
	slug, ok := apiSlugParam(c)
	if !ok {
		return
	}
	var req model.UpdateApiDefinitionRequest
	if err := h.bindDefinition(c, (*model.CreateApiDefinitionRequest)(&req)); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}
	if !stableFlowIDs(req.Definition) {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "flows must be an array with a unique, non-empty string id per flow"))
		return
	}
	userID, _ := middleware.GetUserID(c)
	def, result, err := h.svc.UpsertBySlug(c.Request.Context(), slug, &req, &userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DB_ERROR", err.Error()))
		return
	}
	idStr := def.ID.String()
	switch result {
	case repository.UpsertCreated:
		h.audit.LogSuccess(c, "CREATE", "api_definition", &idStr, auditDetails(req.Name))
		c.JSON(http.StatusCreated, model.NewDataResponse(def))
		return
	case repository.UpsertUpdated:
		h.audit.LogSuccess(c, "UPDATE", "api_definition", &idStr, auditDetails(""))
	}
	c.JSON(http.StatusOK, model.NewDataResponse(def))
}

func (h *ApiDefinitionHandler) Deploy(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid ID"))
		return
	}

	userID, _ := middleware.GetUserID(c)
	def, err := h.svc.Deploy(c.Request.Context(), id, middleware.GetEnvironmentID(c), &userID)
	if err != nil {
		h.deployFailure(c, err)
		return
	}

	idStr := id.String()
	h.audit.LogSuccess(c, "DEPLOY", "api_definition", &idStr, auditDetails(""))
	c.JSON(http.StatusOK, model.NewDataResponse(def))
}

// deployFailure answers a deployment that failed, and says why.
func (h *ApiDefinitionHandler) deployFailure(c *gin.Context, err error) string {
	if errors.Is(err, service.ErrApiNotFound) {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "API definition not found"))
		return "not found"
	}
	if h.versioned && errors.Is(err, service.ErrDefinitionShape) {
		c.JSON(http.StatusUnprocessableEntity, model.NewErrorResponse("INVALID_DEFINITION", "The API definition contains a field of the wrong type"))
		return "invalid definition"
	}
	if errors.Is(err, service.ErrUnsupportedPlugin) {
		c.JSON(http.StatusUnprocessableEntity, model.NewErrorResponse("UNSUPPORTED_PLUGIN", err.Error()))
		return err.Error()
	}
	if errors.Is(err, service.ErrGraphQLMatchInvalid) {
		c.JSON(http.StatusUnprocessableEntity, model.NewErrorResponse("GRAPHQL_MATCH_INVALID", err.Error()))
		return err.Error()
	}
	if service.IsPlanSnapshotTooLarge(err) {
		planSnapshotTooLarge(c)
		return err.Error()
	}
	// Where the API adhered to its plans, a definition that would bypass
	// them is refused: each blocker is a code and where it was found.
	var adhesion *service.AdhesionRefusedError
	if errors.As(err, &adhesion) {
		resp := model.NewErrorResponse("ADHESION_REFUSED", service.ErrAdhesionRefused.Error())
		resp.Error.Details = adhesion.Blockers
		c.JSON(http.StatusConflict, resp)
		return err.Error()
	}
	// Another API's deployment, or a rollback, would leave a route over an
	// API protected by plans: each overlapping route is named.
	var overlap *service.RouteOverlapError
	if errors.As(err, &overlap) {
		resp := model.NewErrorResponse("OVERLAPPING_ROUTE", service.ErrRouteOverlap.Error())
		resp.Error.Details = overlap.Blockers
		c.JSON(http.StatusConflict, resp)
		return err.Error()
	}
	// The gateway refused what the API makes of the definition: the
	// definition is to be fixed, and the refusal says why.
	var refused *service.GatewayError
	if errors.As(err, &refused) && refused.Status >= 400 && refused.Status < 500 {
		c.JSON(http.StatusUnprocessableEntity, model.NewErrorResponse("GATEWAY_REFUSED", refused.Message))
		return refused.Message
	}
	c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DEPLOY_ERROR", err.Error()))
	return "deployment failed"
}

func (h *ApiDefinitionHandler) Delete(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid ID"))
		return
	}

	if err := h.svc.Delete(c.Request.Context(), id); err != nil {
		if errors.Is(err, service.ErrConcurrentDeployment) {
			c.JSON(http.StatusConflict, model.NewErrorResponse("CONCURRENT_DEPLOYMENT", err.Error()))
			return
		}
		if errors.Is(err, service.ErrApiHasOpenPlans) {
			c.JSON(http.StatusConflict, model.NewErrorResponse("API_HAS_OPEN_PLANS", err.Error()))
			return
		}
		if errors.Is(err, service.ErrApiNotFound) {
			c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "API definition not found"))
			return
		}
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DB_ERROR", err.Error()))
		return
	}

	idStr := id.String()
	h.audit.LogSuccess(c, "DELETE", "api_definition", &idStr, auditDetails(""))
	c.JSON(http.StatusOK, model.NewDataResponse(map[string]string{"message": "deleted"}))
}

func (h *ApiDefinitionHandler) Clone(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid ID"))
		return
	}

	var req model.CloneApiDefinitionRequest
	c.ShouldBindJSON(&req)

	userID, _ := middleware.GetUserID(c)
	cloned, err := h.svc.Clone(c.Request.Context(), id, &req, &userID)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", err.Error()))
			return
		}
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("CLONE_ERROR", err.Error()))
		return
	}

	idStr := id.String()
	h.audit.LogSuccess(c, "CLONE", "api_definition", &idStr, auditDetails(cloned.Version))
	c.JSON(http.StatusCreated, model.NewDataResponse(cloned))
}

func (h *ApiDefinitionHandler) GetVersions(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid ID"))
		return
	}

	existing, err := h.svc.Get(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DB_ERROR", err.Error()))
		return
	}
	if existing == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "API not found"))
		return
	}

	versions, err := h.svc.GetVersions(c.Request.Context(), existing.ApiGroupID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DB_ERROR", err.Error()))
		return
	}
	if versions == nil {
		versions = []model.ApiDefinition{}
	}
	c.JSON(http.StatusOK, model.NewDataResponse(versions))
}

func (h *ApiDefinitionHandler) Deprecate(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid ID"))
		return
	}

	var req model.DeprecateApiDefinitionRequest
	c.ShouldBindJSON(&req)

	result, err := h.svc.Deprecate(c.Request.Context(), id, &req)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "only active") {
			status = http.StatusConflict
		} else if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		c.JSON(status, model.NewErrorResponse("LIFECYCLE_ERROR", err.Error()))
		return
	}

	idStr := id.String()
	h.audit.LogSuccess(c, "DEPRECATE", "api_definition", &idStr, auditDetails(""))
	c.JSON(http.StatusOK, model.NewDataResponse(result))
}

func (h *ApiDefinitionHandler) Retire(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid ID"))
		return
	}

	result, err := h.svc.Retire(c.Request.Context(), id)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "only deprecated") {
			status = http.StatusConflict
		} else if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		c.JSON(status, model.NewErrorResponse("LIFECYCLE_ERROR", err.Error()))
		return
	}

	idStr := id.String()
	h.audit.LogSuccess(c, "RETIRE", "api_definition", &idStr, auditDetails(""))
	c.JSON(http.StatusOK, model.NewDataResponse(result))
}

func (h *ApiDefinitionHandler) Undeprecate(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid ID"))
		return
	}

	result, err := h.svc.Undeprecate(c.Request.Context(), id)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "only deprecated") {
			status = http.StatusConflict
		} else if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		c.JSON(status, model.NewErrorResponse("LIFECYCLE_ERROR", err.Error()))
		return
	}

	idStr := id.String()
	h.audit.LogSuccess(c, "UNDEPRECATE", "api_definition", &idStr, auditDetails(""))
	c.JSON(http.StatusOK, model.NewDataResponse(result))
}

// DiffBetweenEnvs compares the definition snapshots of an API between two environments.
// GET /api/apis/:id/diff?env_a=UUID&env_b=UUID
func (h *ApiDefinitionHandler) DiffBetweenEnvs(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid ID"))
		return
	}

	envAStr := c.Query("env_a")
	envBStr := c.Query("env_b")
	if envAStr == "" || envBStr == "" {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "env_a and env_b query params are required"))
		return
	}

	envA, err := uuid.Parse(envAStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "invalid env_a UUID"))
		return
	}
	envB, err := uuid.Parse(envBStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "invalid env_b UUID"))
		return
	}

	diff, err := h.svc.DiffBetweenEnvs(c.Request.Context(), id, envA, envB)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not deployed") || strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		c.JSON(status, model.NewErrorResponse("DIFF_ERROR", err.Error()))
		return
	}

	c.JSON(http.StatusOK, model.NewDataResponse(diff))
}

func (h *ApiDefinitionHandler) ListDeployments(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid ID"))
		return
	}

	deployments, err := h.svc.ListDeployments(c.Request.Context(), id)
	if errors.Is(err, service.ErrApiNotFound) {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "API definition not found"))
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("DB_ERROR", err.Error()))
		return
	}
	if deployments == nil {
		deployments = []model.ApiDeployment{}
	}
	c.JSON(http.StatusOK, model.NewDataResponse(deployments))
}
