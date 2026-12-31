// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

const (
	apiTokenNameMax        = 100
	apiTokenDescriptionMax = 500
	apiTokenPermissionsMax = 100
	// apiTokenLifetimeMax bounds a token's expiry: a year and a day.
	apiTokenLifetimeMax = 366 * 24 * time.Hour
)

// APITokenHandler manages API tokens: automation calling the admin API on
// behalf of a user, its owner.
type APITokenHandler struct {
	tokens    *repository.APITokenRepository
	auditor   *middleware.AuditLogger
	logger    *zap.Logger
	versioned bool
}

func NewAPITokenHandler(tokens *repository.APITokenRepository, auditor *middleware.AuditLogger, logger *zap.Logger) *APITokenHandler {
	return &APITokenHandler{tokens: tokens, auditor: auditor, logger: logger}
}

// Versioned applies the request schema for automation to a separate copy.
func (h *APITokenHandler) Versioned() *APITokenHandler {
	if h == nil {
		return nil
	}
	v1 := *h
	v1.versioned = true
	return &v1
}

func (h *APITokenHandler) bindCreate(c *gin.Context, req *model.CreateAPITokenRequest) error {
	if !h.versioned {
		return c.ShouldBindJSON(req)
	}
	var owner *string
	if err := bindV1Object(c, map[string]any{
		"name": &req.Name, "description": &req.Description, "permissions": &req.Permissions,
		"expires_at": &req.ExpiresAt, "owner_id": &owner,
	}); err != nil {
		return err
	}
	// maxLength applies to the supplied string, before trimming.
	if utf8.RuneCountInString(req.Name) > apiTokenNameMax || utf8.RuneCountInString(req.Description) > apiTokenDescriptionMax {
		return errors.New("invalid token name or description length")
	}
	if owner != nil {
		id, err := uuid.Parse(*owner)
		if err != nil || len(*owner) != 36 {
			return errors.New("invalid owner_id")
		}
		req.OwnerID = &id
	}
	return nil
}

// RegisterAPITokenRoutes serves /api-tokens under the admin API. Creating
// a token needs a person's session; a token can list and revoke.
func RegisterAPITokenRoutes(api *gin.RouterGroup, h *APITokenHandler) {
	tokens := api.Group("/api-tokens")
	tokens.GET("", h.List)
	tokens.GET("/:id", h.Get)
	tokens.POST("", middleware.RequireSession(), h.Create)
	tokens.DELETE("/:id", h.Revoke)
}

func (h *APITokenHandler) internal(c *gin.Context, what string, err error) {
	h.logger.Error(what, zap.Error(err))
	c.JSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL", "Internal error"))
}

func badRequest(c *gin.Context, message string) {
	c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", message))
}

// Create issues a token for the caller, or with users:write for another
// user. Each permission must be held both by the caller and by the
// owner's role, so a token never grants more than either holds.
func (h *APITokenHandler) Create(c *gin.Context) {
	caller, _ := middleware.GetUserID(c)
	var req model.CreateAPITokenRequest
	if err := h.bindCreate(c, &req); err != nil {
		badRequest(c, "invalid request body")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Description = strings.TrimSpace(req.Description)
	switch n := utf8.RuneCountInString(req.Name); {
	case n == 0:
		badRequest(c, "name is required")
		return
	case n > apiTokenNameMax:
		badRequest(c, fmt.Sprintf("name must be at most %d characters", apiTokenNameMax))
		return
	}
	if utf8.RuneCountInString(req.Description) > apiTokenDescriptionMax {
		badRequest(c, fmt.Sprintf("description must be at most %d characters", apiTokenDescriptionMax))
		return
	}
	if len(req.Permissions) == 0 || len(req.Permissions) > apiTokenPermissionsMax {
		badRequest(c, fmt.Sprintf("permissions must list 1 to %d permissions", apiTokenPermissionsMax))
		return
	}
	seen := map[string]bool{}
	perms := make([]string, 0, len(req.Permissions))
	for _, p := range req.Permissions {
		if !model.ValidPermission(p) {
			badRequest(c, "invalid permission: "+p)
			return
		}
		if !seen[p] {
			seen[p] = true
			perms = append(perms, p)
		}
	}
	req.Permissions = perms
	now := time.Now()
	if !req.ExpiresAt.After(now) || req.ExpiresAt.Sub(now) > apiTokenLifetimeMax {
		badRequest(c, "expires_at must be in the future and at most 366 days away")
		return
	}

	owner := caller
	if req.OwnerID != nil && *req.OwnerID != caller {
		if !middleware.HasPermission(c, "users:write") {
			c.JSON(http.StatusForbidden, model.NewErrorResponse("FORBIDDEN", "Insufficient permissions"))
			return
		}
		owner = *req.OwnerID
	}
	for _, p := range req.Permissions {
		if !middleware.HasPermission(c, p) {
			c.JSON(http.StatusForbidden, model.NewErrorResponse("FORBIDDEN", "permission not held: "+p))
			return
		}
	}

	token, shown, hash, err := model.NewAPIToken()
	if err != nil {
		h.internal(c, "drawing an API token", err)
		return
	}
	created, err := h.tokens.Create(c.Request.Context(), owner, caller, &req, shown, hash)
	if err != nil {
		var denied *repository.TokenPermissionDenied
		switch {
		case errors.Is(err, repository.ErrTokenOwnerMissing):
			badRequest(c, "owner not found")
		case errors.Is(err, repository.ErrTokenOwnerInactive):
			badRequest(c, "owner is inactive")
		case errors.Is(err, repository.ErrTokenExpiry):
			badRequest(c, "expires_at must be in the future")
		case errors.Is(err, repository.ErrTokenIssuerDenied):
			c.JSON(http.StatusForbidden, model.NewErrorResponse("FORBIDDEN", "Insufficient permissions"))
		case errors.As(err, &denied):
			c.JSON(http.StatusForbidden, model.NewErrorResponse("FORBIDDEN", denied.Error()))
		default:
			h.internal(c, "storing an API token", err)
		}
		return
	}
	id := created.ID.String()
	details, _ := json.Marshal(map[string]any{"name": created.Name, "owner_id": created.OwnerID,
		"permissions": created.Permissions, "expires_at": created.ExpiresAt})
	h.auditor.LogSuccess(c, "create", "api_token", &id, string(details))
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusCreated, model.NewDataResponse(model.CreatedAPIToken{APIToken: *created, Token: token}))
}

// List is the caller's tokens, or with users:read another user's
// (owner_id).
func (h *APITokenHandler) List(c *gin.Context) {
	caller, _ := middleware.GetUserID(c)
	owner := caller
	if raw := c.Query("owner_id"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			badRequest(c, "invalid owner_id")
			return
		}
		if id != caller && !middleware.HasPermission(c, "users:read") {
			c.JSON(http.StatusForbidden, model.NewErrorResponse("FORBIDDEN", "Insufficient permissions"))
			return
		}
		owner = id
	}
	tokens, err := h.tokens.ListByOwner(c.Request.Context(), owner)
	if err != nil {
		h.internal(c, "listing API tokens", err)
		return
	}
	c.JSON(http.StatusOK, model.NewDataResponse(tokens))
}

// visible is the token id names, when the caller may see it with
// permission (users:read to read, users:write to revoke) or owns it.
func (h *APITokenHandler) visible(c *gin.Context, permission string) (*model.APIToken, bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		badRequest(c, "invalid token ID")
		return nil, false
	}
	t, err := h.tokens.Get(c.Request.Context(), id)
	if err != nil {
		h.internal(c, "reading an API token", err)
		return nil, false
	}
	caller, _ := middleware.GetUserID(c)
	// Account owners can manage their tokens in a session. Automation
	// can revoke itself, but needs users:write to revoke any other token.
	own := t != nil && t.OwnerID == caller
	if acting, ok := middleware.GetAPITokenID(c); ok && permission == "users:write" {
		own = own && acting == id
	}
	if t == nil || (!own && !middleware.HasPermission(c, permission)) {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "API token not found"))
		return nil, false
	}
	return t, true
}

// Get is one token, without its secret.
func (h *APITokenHandler) Get(c *gin.Context) {
	if t, ok := h.visible(c, "users:read"); ok {
		c.JSON(http.StatusOK, model.NewDataResponse(t))
	}
}

// Revoke ends a token at once. Revoking it again answers the same token.
func (h *APITokenHandler) Revoke(c *gin.Context) {
	t, ok := h.visible(c, "users:write")
	if !ok {
		return
	}
	caller, _ := middleware.GetUserID(c)
	revoked, err := h.tokens.Revoke(c.Request.Context(), t.ID, caller)
	if err != nil {
		h.internal(c, "revoking an API token", err)
		return
	}
	if revoked == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "API token not found"))
		return
	}
	id := revoked.ID.String()
	details, _ := json.Marshal(map[string]any{"name": revoked.Name, "owner_id": revoked.OwnerID})
	h.auditor.LogSuccess(c, "revoke", "api_token", &id, string(details))
	c.JSON(http.StatusOK, model.NewDataResponse(revoked))
}
