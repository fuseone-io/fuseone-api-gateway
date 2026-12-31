// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// serviceAccountDescriptionMax bounds a service account's description.
const serviceAccountDescriptionMax = 500

// serviceTokenRefused are permissions no service account's token holds:
// the wildcard, and the power to manage people or service accounts.
var serviceTokenRefused = []string{"*", "users:write", repository.ServiceAccountManagement}

// ServiceAccountHandler manages service accounts and their tokens.
type ServiceAccountHandler struct {
	accounts  *repository.ServiceAccountRepository
	tokens    *repository.APITokenRepository
	auditor   Auditor
	logger    *zap.Logger
	versioned bool
}

func NewServiceAccountHandler(accounts *repository.ServiceAccountRepository, tokens *repository.APITokenRepository,
	auditor Auditor, logger *zap.Logger) *ServiceAccountHandler {
	return &ServiceAccountHandler{accounts: accounts, tokens: tokens, auditor: auditor, logger: logger}
}

// Versioned applies the request schema for automation to a separate copy.
func (h *ServiceAccountHandler) Versioned() *ServiceAccountHandler {
	if h == nil {
		return nil
	}
	v1 := *h
	v1.versioned = true
	return &v1
}

// RegisterServiceAccountRoutes serves /service-accounts on g. Reading needs
// service_accounts:read; every change needs a person's session holding
// service_accounts:write, which the database checks again.
func RegisterServiceAccountRoutes(g *gin.RouterGroup, h *ServiceAccountHandler) {
	read := middleware.RequirePermission("service_accounts:read")
	write := []gin.HandlerFunc{middleware.RequireSession(), middleware.RequirePermission(repository.ServiceAccountManagement)}
	accounts := g.Group("/service-accounts")
	accounts.GET("", read, h.List)
	accounts.GET("/:id", read, h.Get)
	accounts.GET("/:id/tokens", read, h.ListTokens)
	accounts.POST("", append(write, h.Create)...)
	accounts.PATCH("/:id", append(write, h.Update)...)
	accounts.DELETE("/:id", append(write, h.Retire)...)
	accounts.POST("/:id/tokens", append(write, h.IssueToken)...)
	accounts.DELETE("/:id/tokens/:tokenId", append(write, h.RevokeToken)...)
}

func (h *ServiceAccountHandler) internal(c *gin.Context, what string, err error) {
	h.logger.Error(what, zap.Error(err))
	c.JSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL", "Internal error"))
}

func accountNotFound(c *gin.Context) {
	c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "service account not found"))
}

// pathID applies the UUID format of the v1 schema to both path parameters.
func (h *ServiceAccountHandler) pathID(c *gin.Context, param, label string) (uuid.UUID, bool) {
	raw := c.Param(param)
	id, err := uuid.Parse(raw)
	if err != nil || (h.versioned && len(raw) != 36) {
		badRequest(c, "invalid "+label+" ID")
		return uuid.Nil, false
	}
	return id, true
}

// accountRefused answers a change the account's state or the grantor's
// authority refused, and reports whether err was one.
func accountRefused(c *gin.Context, err error) bool {
	var beyond *repository.RoleBeyondGrantor
	switch {
	case refused(c, err):
	case errors.Is(err, repository.ErrTokenIssuerDenied):
		forbidden(c)
	case errors.As(err, &beyond):
		c.JSON(http.StatusForbidden, model.NewErrorResponse("FORBIDDEN", beyond.Error()))
	case errors.Is(err, repository.ErrServiceAccountRetired):
		c.JSON(http.StatusConflict, model.NewErrorResponse("SERVICE_ACCOUNT_RETIRED", "service account is retired"))
	case errors.Is(err, repository.ErrServiceAccountSuspended):
		c.JSON(http.StatusConflict, model.NewErrorResponse("SERVICE_ACCOUNT_SUSPENDED", "service account is suspended"))
	case errors.Is(err, repository.ErrServiceAccountTokensActive):
		c.JSON(http.StatusConflict, model.NewErrorResponse("TOKENS_ACTIVE", "revoke the service account's tokens first"))
	default:
		return false
	}
	return true
}

func (h *ServiceAccountHandler) audit(c *gin.Context, action string, a *model.ServiceAccount, details map[string]any) {
	id := a.ID.String()
	details["username"] = a.Username
	raw, _ := json.Marshal(details)
	h.auditor.LogSuccess(c, action, "service_account", &id, string(raw))
}

// checkNames trims the names and description sent and answers 400 unless
// they fit: a nil field is not checked.
func (h *ServiceAccountHandler) checkNames(c *gin.Context, username, displayName, description *string) bool {
	fields := []accountField{}
	for _, f := range []struct {
		value    *string
		field    func(string) accountField
		required bool
	}{
		{username, usernameField, true},
		{displayName, displayNameField, true},
		{description, func(v string) accountField {
			return accountField{"description", v, serviceAccountDescriptionMax}
		}, false},
	} {
		if f.value == nil {
			continue
		}
		raw := *f.value
		*f.value = strings.TrimSpace(raw)
		measured := *f.value
		if h.versioned {
			// OpenAPI maxLength applies to the value supplied by the client.
			measured = raw
		}
		field := f.field(measured)
		if f.required && *f.value == "" {
			badRequest(c, field.name+" is required")
			return false
		}
		fields = append(fields, field)
	}
	if long := overLength(fields...); long != "" {
		badRequest(c, long)
		return false
	}
	return true
}

func (h *ServiceAccountHandler) bindCreate(c *gin.Context, req *model.CreateServiceAccountRequest) error {
	if !h.versioned {
		return c.ShouldBindJSON(req)
	}
	var role string
	if err := bindV1Object(c, map[string]any{"username": &req.Username, "display_name": &req.DisplayName,
		"description": &req.Description, "role_id": &role}); err != nil {
		return err
	}
	return parseRole(role, &req.RoleID)
}

// parseRole reads a role ID in its canonical form.
func parseRole(raw string, into *uuid.UUID) error {
	id, err := uuid.Parse(raw)
	if err != nil || len(raw) != 36 {
		return errors.New("invalid role_id")
	}
	*into = id
	return nil
}

func (h *ServiceAccountHandler) bindUpdate(c *gin.Context, req *model.UpdateServiceAccountRequest) error {
	if !h.versioned {
		return c.ShouldBindJSON(req)
	}
	var role *string
	if err := bindV1Object(c, map[string]any{"display_name": &req.DisplayName,
		"description": &req.Description, "role_id": &role, "status": &req.Status}); err != nil {
		return err
	}
	if role != nil {
		req.RoleID = new(uuid.UUID)
		return parseRole(*role, req.RoleID)
	}
	return nil
}

// Create makes a service account. Its role must stay within what the
// person creating it holds in the session and in the current role.
func (h *ServiceAccountHandler) Create(c *gin.Context) {
	var req model.CreateServiceAccountRequest
	if err := h.bindCreate(c, &req); err != nil {
		badRequest(c, "invalid request body")
		return
	}
	if req.RoleID == uuid.Nil {
		badRequest(c, "role_id is required")
		return
	}
	if !h.checkNames(c, &req.Username, &req.DisplayName, &req.Description) {
		return
	}
	by, _ := middleware.GetUserID(c)
	a, err := h.accounts.Create(c.Request.Context(), by, middleware.GetPermissions(c), &req)
	if err != nil {
		if !accountRefused(c, err) {
			h.internal(c, "creating a service account", err)
		}
		return
	}
	h.audit(c, "create", a, map[string]any{"role_id": a.RoleID, "display_name": a.DisplayName})
	c.JSON(http.StatusCreated, model.NewDataResponse(a))
}

// List is every service account, retired ones included.
func (h *ServiceAccountHandler) List(c *gin.Context) {
	accounts, err := h.accounts.List(c.Request.Context())
	if err != nil {
		h.internal(c, "listing service accounts", err)
		return
	}
	c.JSON(http.StatusOK, model.NewDataResponse(accounts))
}

// account is the service account the path names, answering 400 or 404
// when there is none.
func (h *ServiceAccountHandler) account(c *gin.Context) (*model.ServiceAccount, bool) {
	id, ok := h.pathID(c, "id", "service account")
	if !ok {
		return nil, false
	}
	a, err := h.accounts.Get(c.Request.Context(), id)
	if err != nil {
		h.internal(c, "reading a service account", err)
		return nil, false
	}
	if a == nil {
		accountNotFound(c)
		return nil, false
	}
	return a, true
}

// Get is one service account.
func (h *ServiceAccountHandler) Get(c *gin.Context) {
	if a, ok := h.account(c); ok {
		c.JSON(http.StatusOK, model.NewDataResponse(a))
	}
}

// Update changes what is sent. Suspending is reversible; a new role, or
// making the account active again, must stay within what the person holds.
func (h *ServiceAccountHandler) Update(c *gin.Context) {
	id, ok := h.pathID(c, "id", "service account")
	if !ok {
		return
	}
	var req model.UpdateServiceAccountRequest
	if err := h.bindUpdate(c, &req); err != nil {
		badRequest(c, "invalid request body")
		return
	}
	if req.DisplayName == nil && req.Description == nil && req.RoleID == nil && req.Status == nil {
		badRequest(c, "at least one of display_name, description, role_id or status is required")
		return
	}
	if req.Status != nil && *req.Status != model.ServiceAccountActive && *req.Status != model.ServiceAccountSuspended {
		badRequest(c, "status must be active or suspended")
		return
	}
	if req.RoleID != nil && *req.RoleID == uuid.Nil {
		badRequest(c, "invalid role_id")
		return
	}
	if !h.checkNames(c, nil, req.DisplayName, req.Description) {
		return
	}
	by, _ := middleware.GetUserID(c)
	a, was, err := h.accounts.Update(c.Request.Context(), id, by, middleware.GetPermissions(c), &req)
	if err != nil {
		if !accountRefused(c, err) {
			h.internal(c, "changing a service account", err)
		}
		return
	}
	if a == nil {
		accountNotFound(c)
		return
	}
	action := "update"
	if was != a.Status {
		action = map[string]string{model.ServiceAccountActive: "reactivate", model.ServiceAccountSuspended: "suspend"}[a.Status]
	}
	h.audit(c, action, a, map[string]any{"changes": req})
	c.JSON(http.StatusOK, model.NewDataResponse(a))
}

// Retire ends a service account for good once none of its tokens is live.
// Its name stays taken.
func (h *ServiceAccountHandler) Retire(c *gin.Context) {
	id, ok := h.pathID(c, "id", "service account")
	if !ok {
		return
	}
	by, _ := middleware.GetUserID(c)
	a, changed, err := h.accounts.Retire(c.Request.Context(), id, by)
	if err != nil {
		if !accountRefused(c, err) {
			h.internal(c, "retiring a service account", err)
		}
		return
	}
	if a == nil {
		accountNotFound(c)
		return
	}
	if changed {
		h.audit(c, "retire", a, map[string]any{})
	}
	c.JSON(http.StatusOK, model.NewDataResponse(a))
}

// ListTokens is the service account's tokens, without their secrets.
func (h *ServiceAccountHandler) ListTokens(c *gin.Context) {
	a, ok := h.account(c)
	if !ok {
		return
	}
	tokens, err := h.tokens.ListByServiceAccount(c.Request.Context(), a.ID)
	if err != nil {
		h.internal(c, "listing a service account's tokens", err)
		return
	}
	c.JSON(http.StatusOK, model.NewDataResponse(tokens))
}

// IssueToken issues a token acting as the service account. Each
// permission must be held by the person issuing it, in the session and in
// the current role, and by the account's current role.
func (h *ServiceAccountHandler) IssueToken(c *gin.Context) {
	id, ok := h.pathID(c, "id", "service account")
	if !ok {
		return
	}
	var req model.CreateAPITokenRequest
	if err := bindTokenRequest(c, h.versioned, false, &req); err != nil {
		badRequest(c, "invalid request body")
		return
	}
	if !checkTokenRequest(c, &req) {
		return
	}
	for _, p := range req.Permissions {
		for _, no := range serviceTokenRefused {
			if p == no {
				badRequest(c, fmt.Sprintf("a service account's token cannot hold %s", p))
				return
			}
		}
	}
	if !holdsAll(c, req.Permissions) {
		return
	}
	token, shown, hash, err := model.NewAPIToken()
	if err != nil {
		h.internal(c, "drawing an API token", err)
		return
	}
	by, _ := middleware.GetUserID(c)
	created, err := h.tokens.CreateForServiceAccount(c.Request.Context(), id, by, &req, shown, hash)
	if err != nil {
		switch {
		case errors.Is(err, repository.ErrTokenOwnerMissing):
			accountNotFound(c)
		case tokenRefused(c, err), accountRefused(c, err):
		default:
			h.internal(c, "storing an API token", err)
		}
		return
	}
	auditTokenIssued(c, h.auditor, created)
	answerIssued(c, created, token)
}

// RevokeToken ends one of the service account's tokens at once. Revoking
// it again answers the same token.
func (h *ServiceAccountHandler) RevokeToken(c *gin.Context) {
	id, ok := h.pathID(c, "id", "service account")
	if !ok {
		return
	}
	tokenID, ok := h.pathID(c, "tokenId", "token")
	if !ok {
		return
	}
	by, _ := middleware.GetUserID(c)
	revoked, err := h.tokens.RevokeForServiceAccount(c.Request.Context(), tokenID, id, by)
	if err != nil {
		if !accountRefused(c, err) {
			h.internal(c, "revoking an API token", err)
		}
		return
	}
	if revoked == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "API token not found"))
		return
	}
	auditTokenRevoked(c, h.auditor, revoked)
	c.JSON(http.StatusOK, model.NewDataResponse(revoked))
}

// RegisterServiceAccountConsoleRoutes serves what the console needs on top
// of the versioned routes: the roles a manager may give a service account,
// for a manager without users:read.
func RegisterServiceAccountConsoleRoutes(g *gin.RouterGroup, h *ServiceAccountHandler) {
	g.GET("/service-accounts/roles", middleware.RequireSession(),
		middleware.RequirePermission(repository.ServiceAccountManagement), h.AssignableRoles)
}

// AssignableRoles are the roles the caller may give a service account now,
// with what the form needs of them alone. Creating or changing an account
// checks the same again.
func (h *ServiceAccountHandler) AssignableRoles(c *gin.Context) {
	by, _ := middleware.GetUserID(c)
	roles, err := h.accounts.AssignableRoles(c.Request.Context(), by, middleware.GetPermissions(c))
	if err != nil {
		if !accountRefused(c, err) {
			h.internal(c, "listing assignable roles", err)
		}
		return
	}
	c.JSON(http.StatusOK, model.NewDataResponse(roles))
}
