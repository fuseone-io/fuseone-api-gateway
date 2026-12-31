// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

type UserHandler struct {
	userRepo              *repository.UserRepository
	auditor               *middleware.AuditLogger
	retirePortalConsumers func(context.Context, uuid.UUID)
	logger                *zap.Logger
}

func NewUserHandler(userRepo *repository.UserRepository, auditor *middleware.AuditLogger, logger *zap.Logger) *UserHandler {
	return &UserHandler{userRepo: userRepo, auditor: auditor, logger: logger}
}

// internal answers a failure in general terms and logs its detail.
func (h *UserHandler) internal(c *gin.Context, what string, err error) {
	h.logger.Error(what, zap.Error(err))
	c.JSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL", "Internal error"))
}

// refused answers a write the account's constraints refused, and reports
// whether it was one.
func refused(c *gin.Context, err error) bool {
	switch {
	case errors.Is(err, repository.ErrUsernameTaken):
		c.JSON(http.StatusConflict, model.NewErrorResponse("USERNAME_TAKEN", "Username already in use"))
	case errors.Is(err, repository.ErrEmailTaken):
		c.JSON(http.StatusConflict, model.NewErrorResponse("EMAIL_TAKEN", "Email already in use"))
	case errors.Is(err, repository.ErrRoleNotFound):
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "role not found"))
	default:
		return false
	}
	return true
}

// OnAccountDisabled schedules portal cleanup after a deactivation or deletion.
func (h *UserHandler) OnAccountDisabled(f func(context.Context, uuid.UUID)) {
	h.retirePortalConsumers = f
}

// List returns paginated users with optional search.
func (h *UserHandler) List(c *gin.Context) {
	search := c.Query("search")
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))

	users, total, err := h.userRepo.ListWithSearch(c.Request.Context(), search, page, pageSize)
	if err != nil {
		h.internal(c, "listing the users", err)
		return
	}

	// Strip sensitive fields
	for i := range users {
		users[i].PasswordHash = nil
		users[i].TOTPSecret = ""
	}

	if users == nil {
		users = []model.User{}
	}

	c.JSON(http.StatusOK, gin.H{"data": users, "total": total})
}

// Get returns a single user.
func (h *UserHandler) Get(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "invalid user ID"))
		return
	}

	user, err := h.userRepo.GetPersonByID(c.Request.Context(), id)
	if err != nil {
		h.internal(c, "reading a user", err)
		return
	}
	if user == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "user not found"))
		return
	}

	user.PasswordHash = nil
	user.TOTPSecret = ""

	c.JSON(http.StatusOK, model.NewDataResponse(user))
}

type createUserRequest struct {
	Username    string  `json:"username" binding:"required"`
	Email       *string `json:"email"`
	DisplayName string  `json:"display_name" binding:"required"`
	Password    string  `json:"password" binding:"required,min=6"`
	RoleID      string  `json:"role_id" binding:"required"`
	IsActive    bool    `json:"is_active"`
}

// Create creates a new user.
func (h *UserHandler) Create(c *gin.Context) {
	var req createUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}

	roleID, err := uuid.Parse(req.RoleID)
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "invalid role_id"))
		return
	}
	email := ""
	if req.Email != nil {
		email = *req.Email
	}
	if long := overLength(usernameField(req.Username), emailField(email), displayNameField(req.DisplayName)); long != "" {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", long))
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		h.internal(c, "hashing a password", err)
		return
	}
	hashStr := string(hash)

	user := &model.User{
		Username:     req.Username,
		Email:        req.Email,
		DisplayName:  req.DisplayName,
		PasswordHash: &hashStr,
		RoleID:       roleID,
		IsActive:     req.IsActive,
	}

	if err := h.userRepo.Create(c.Request.Context(), user); err != nil {
		if !refused(c, err) {
			h.internal(c, "creating a user", err)
		}
		return
	}

	// Fetch full user with role_name
	created, err := h.userRepo.GetPersonByID(c.Request.Context(), user.ID)
	if err == nil && created == nil {
		err = errors.New("the user created is gone")
	}
	if err != nil {
		h.internal(c, "reading the user created", err)
		return
	}
	created.PasswordHash = nil
	created.TOTPSecret = ""

	idStr := created.ID.String()
	h.auditor.LogSuccess(c, "create", "user", &idStr, "")

	c.JSON(http.StatusCreated, model.NewDataResponse(created))
}

// updateUserRequest: a field left out is kept as it is.
type updateUserRequest struct {
	Username    *string `json:"username"`
	Email       *string `json:"email"`
	DisplayName *string `json:"display_name"`
	RoleID      *string `json:"role_id"`
	IsActive    *bool   `json:"is_active"`
}

// changes reads what the request changes, or why it cannot be written.
func (req updateUserRequest) changes() (repository.AccountChanges, string) {
	ch := repository.AccountChanges{IsActive: req.IsActive}
	if req.Username == nil && req.Email == nil && req.DisplayName == nil && req.RoleID == nil && req.IsActive == nil {
		return ch, "at least one editable field is required"
	}
	if req.Username != nil {
		v := strings.TrimSpace(*req.Username)
		if v == "" {
			return ch, "username must not be empty"
		}
		if long := overLength(usernameField(v)); long != "" {
			return ch, long
		}
		ch.Username = &v
	}
	if req.DisplayName != nil {
		v := strings.TrimSpace(*req.DisplayName)
		if v == "" {
			return ch, "display_name must not be empty"
		}
		if long := overLength(displayNameField(v)); long != "" {
			return ch, long
		}
		ch.DisplayName = &v
	}
	if req.Email != nil {
		// an empty email clears it: no address, not an empty one
		ch.SetEmail = true
		if v := strings.TrimSpace(*req.Email); v != "" {
			if long := overLength(emailField(v)); long != "" {
				return ch, long
			}
			ch.Email = &v
		}
	}
	if req.RoleID != nil {
		roleID, err := uuid.Parse(*req.RoleID)
		if err != nil {
			return ch, "invalid role_id"
		}
		ch.RoleID = &roleID
	}
	return ch, ""
}

// Update writes the fields sent alone (never the password, TOTP or the
// avatar): a concurrent change to any other is kept.
func (h *UserHandler) Update(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "invalid user ID"))
		return
	}

	var req updateUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}
	changes, invalid := req.changes()
	if invalid != "" {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", invalid))
		return
	}

	found, active, err := h.userRepo.UpdateAccount(c.Request.Context(), id, changes)
	if err != nil {
		if !refused(c, err) {
			h.internal(c, "updating a user", err)
		}
		return
	}
	if !found {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "user not found"))
		return
	}

	// The state as written, a deactivation meanwhile included.
	if !active && h.retirePortalConsumers != nil {
		h.retirePortalConsumers(c.Request.Context(), id)
	}
	idStr := id.String()
	h.auditor.LogSuccess(c, "update", "user", &idStr, "")

	updated, err := h.userRepo.GetPersonByID(c.Request.Context(), id)
	if err != nil {
		h.internal(c, "reading the user updated", err)
		return
	}
	if updated == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "user not found"))
		return
	}
	updated.PasswordHash = nil
	updated.TOTPSecret = ""

	c.JSON(http.StatusOK, model.NewDataResponse(updated))
}

type resetPasswordRequest struct {
	NewPassword string `json:"new_password" binding:"required,min=6"`
}

// ResetPassword sets a user's password and ends the user's sessions,
// both or neither.
func (h *UserHandler) ResetPassword(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "invalid user ID"))
		return
	}

	var req resetPasswordRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		h.internal(c, "hashing a password", err)
		return
	}

	found, err := h.userRepo.ResetPassword(c.Request.Context(), id, string(hash))
	if err != nil {
		h.internal(c, "resetting a password", err)
		return
	}
	if !found {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "user not found"))
		return
	}

	idStr := id.String()
	h.auditor.LogSuccess(c, "reset_password", "user", &idStr, "")

	c.JSON(http.StatusOK, model.NewDataResponse(map[string]string{"message": "password reset successfully"}))
}

// Delete deletes a user.
func (h *UserHandler) Delete(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "invalid user ID"))
		return
	}

	// Prevent self-deletion
	currentUserID, ok := middleware.GetUserID(c)
	if ok && currentUserID == id {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "cannot delete your own account"))
		return
	}

	existing, err := h.userRepo.GetPersonByID(c.Request.Context(), id)
	if err != nil {
		h.internal(c, "reading a user", err)
		return
	}
	deleted := false
	if existing != nil {
		if deleted, err = h.userRepo.DeletePerson(c.Request.Context(), id); err != nil {
			h.internal(c, "deleting a user", err)
			return
		}
	}
	if !deleted {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "user not found"))
		return
	}

	if h.retirePortalConsumers != nil {
		h.retirePortalConsumers(c.Request.Context(), id)
	}
	idStr := id.String()
	h.auditor.LogSuccess(c, "delete", "user", &idStr, "")

	c.JSON(http.StatusOK, model.NewDataResponse(map[string]string{"message": "user deleted"}))
}
