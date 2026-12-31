// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

type ProfileHandler struct {
	userRepo *repository.UserRepository
	audit    *middleware.AuditLogger
	logger   *zap.Logger
}

func NewProfileHandler(userRepo *repository.UserRepository, audit *middleware.AuditLogger, logger *zap.Logger) *ProfileHandler {
	return &ProfileHandler{userRepo: userRepo, audit: audit, logger: logger}
}

type updateProfileRequest struct {
	DisplayName string  `json:"display_name" binding:"required"`
	Email       *string `json:"email"`
	AvatarURL   *string `json:"avatar_url"`
}

// UpdateProfile updates the current user's profile: display name, email
// (cleared when absent or empty) and avatar (kept when absent), nothing
// else of the account.
func (h *ProfileHandler) UpdateProfile(c *gin.Context) {
	userID, ok := middleware.GetUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, model.NewErrorResponse("UNAUTHORIZED", "Invalid user"))
		return
	}

	var req updateProfileRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}

	email := req.Email
	if email != nil && *email == "" {
		email = nil // no address, not an empty one
	}
	sent := ""
	if email != nil {
		sent = *email
	}
	if long := overLength(displayNameField(req.DisplayName), emailField(sent)); long != "" {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", long))
		return
	}
	found, err := h.userRepo.UpdateOwnProfile(c.Request.Context(), userID, req.DisplayName, email, req.AvatarURL)
	switch {
	case errors.Is(err, repository.ErrEmailTaken):
		c.JSON(http.StatusConflict, model.NewErrorResponse("EMAIL_TAKEN", "Email already in use"))
		return
	case err != nil:
		h.logger.Error("updating the profile", zap.String("user", userID.String()), zap.Error(err))
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL", "Failed to update profile"))
		return
	case !found:
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "User not found"))
		return
	}

	updated, err := h.userRepo.GetByID(c.Request.Context(), userID)
	if err != nil || updated == nil {
		h.logger.Error("reading the profile updated", zap.String("user", userID.String()), zap.Error(err))
		c.JSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL", "Profile updated but failed to fetch"))
		return
	}
	updated.PasswordHash = nil
	updated.TOTPSecret = ""

	idStr := userID.String()
	h.audit.LogSuccess(c, "update", "profile", &idStr, "")

	c.JSON(http.StatusOK, model.NewDataResponse(updated))
}

type changePasswordRequest struct {
	CurrentPassword string `json:"current_password" binding:"required"`
	NewPassword     string `json:"new_password" binding:"required,min=6"`
}

// account is the signed-in user, read for a change: false when it was
// answered instead (404 when gone, a generic 500 when it cannot be read).
func (h *ProfileHandler) account(c *gin.Context, userID uuid.UUID, action string) (*model.User, bool) {
	user, err := h.userRepo.GetByID(c.Request.Context(), userID)
	if err != nil {
		h.failed(c, userID, action, err)
		return nil, false
	}
	if user == nil {
		c.JSON(http.StatusNotFound, model.NewErrorResponse("NOT_FOUND", "User not found"))
		return nil, false
	}
	return user, true
}

// failed answers an internal failure of action in general terms, its
// detail in the server's log alone.
func (h *ProfileHandler) failed(c *gin.Context, userID uuid.UUID, action string, err error) {
	h.logger.Error("profile: failed to "+action, zap.String("user", userID.String()), zap.Error(err))
	c.JSON(http.StatusInternalServerError, model.NewErrorResponse("INTERNAL", "Failed to "+action))
}

// changedMeanwhile answers a change refused because the account changed
// since it was read: nothing was written.
func changedMeanwhile(c *gin.Context) {
	c.JSON(http.StatusConflict, model.NewErrorResponse("CONFLICT", "Your account changed meanwhile. Reload and try again."))
}

// ChangePassword changes the current user's password after verifying the
// current one, and ends the user's sessions with it: both or neither.
func (h *ProfileHandler) ChangePassword(c *gin.Context) {
	userID, ok := middleware.GetUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, model.NewErrorResponse("UNAUTHORIZED", "Invalid user"))
		return
	}

	var req changePasswordRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}

	user, ok := h.account(c, userID, "change the password")
	if !ok {
		return
	}

	if user.PasswordHash == nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Cannot change password for OAuth-only accounts"))
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(*user.PasswordHash), []byte(req.CurrentPassword)); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Current password is incorrect"))
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		h.failed(c, userID, "change the password", err)
		return
	}

	// Only in place of the hash verified, and with the end of every
	// session: a password changed meanwhile is never overwritten.
	err = h.userRepo.ChangePassword(c.Request.Context(), userID, *user.PasswordHash, string(hash))
	if errors.Is(err, repository.ErrAccountChanged) {
		changedMeanwhile(c)
		return
	}
	if err != nil {
		h.failed(c, userID, "change the password", err)
		return
	}

	idStr := userID.String()
	h.audit.LogSuccess(c, "change_password", "profile", &idStr, "")

	c.JSON(http.StatusOK, model.NewDataResponse(map[string]string{"message": "Password changed successfully"}))
}

// TOTPSetup generates a new TOTP secret and returns the otpauth:// URL.
func (h *ProfileHandler) TOTPSetup(c *gin.Context) {
	userID, ok := middleware.GetUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, model.NewErrorResponse("UNAUTHORIZED", "Invalid user"))
		return
	}

	user, ok := h.account(c, userID, "set up 2FA")
	if !ok {
		return
	}

	if user.TOTPEnabled {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "2FA is already enabled. Disable it first to reconfigure."))
		return
	}

	accountName := user.Username
	if user.Email != nil && *user.Email != "" {
		accountName = *user.Email
	}

	key, err := totp.Generate(totp.GenerateOpts{
		Issuer:      "FuseOne API Gateway",
		AccountName: accountName,
	})
	if err != nil {
		h.failed(c, userID, "set up 2FA", err)
		return
	}

	// Store secret but keep disabled until verified; never over a TOTP
	// enabled meanwhile.
	stored, err := h.userRepo.SetTOTPSecret(c.Request.Context(), userID, key.Secret())
	if err != nil {
		h.failed(c, userID, "set up 2FA", err)
		return
	}
	if !stored {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "2FA is already enabled. Disable it first to reconfigure."))
		return
	}

	c.JSON(http.StatusOK, model.NewDataResponse(map[string]string{
		"secret": key.Secret(),
		"url":    key.URL(),
	}))
}

type totpEnableRequest struct {
	Code string `json:"code" binding:"required,len=6"`
}

// TOTPEnable verifies a TOTP code and enables 2FA.
func (h *ProfileHandler) TOTPEnable(c *gin.Context) {
	userID, ok := middleware.GetUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, model.NewErrorResponse("UNAUTHORIZED", "Invalid user"))
		return
	}

	var req totpEnableRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}

	user, ok := h.account(c, userID, "enable 2FA")
	if !ok {
		return
	}

	if user.TOTPEnabled {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "2FA is already enabled"))
		return
	}

	if user.TOTPSecret == "" {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Run TOTP setup first"))
		return
	}

	if !totp.Validate(req.Code, user.TOTPSecret) {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid verification code"))
		return
	}

	// Only the secret the code was checked against, still not enabled.
	enabled, err := h.userRepo.EnableTOTP(c.Request.Context(), userID, user.TOTPSecret)
	if err != nil {
		h.failed(c, userID, "enable 2FA", err)
		return
	}
	if !enabled {
		changedMeanwhile(c)
		return
	}

	idStr := userID.String()
	h.audit.LogSuccess(c, "enable_totp", "profile", &idStr, "")

	c.JSON(http.StatusOK, model.NewDataResponse(map[string]string{"message": "2FA enabled successfully"}))
}

type totpDisableRequest struct {
	Password string `json:"password" binding:"required"`
}

// TOTPDisable disables 2FA after verifying the user's password.
func (h *ProfileHandler) TOTPDisable(c *gin.Context) {
	userID, ok := middleware.GetUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, model.NewErrorResponse("UNAUTHORIZED", "Invalid user"))
		return
	}

	var req totpDisableRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", err.Error()))
		return
	}

	user, ok := h.account(c, userID, "disable 2FA")
	if !ok {
		return
	}

	if !user.TOTPEnabled {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "2FA is not enabled"))
		return
	}

	if user.PasswordHash == nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Cannot verify password for OAuth-only accounts"))
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(*user.PasswordHash), []byte(req.Password)); err != nil {
		c.JSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid password"))
		return
	}

	// Only for the same enrollment and with the password just verified.
	disabled, err := h.userRepo.DisableTOTP(c.Request.Context(), userID, *user.PasswordHash, user.TOTPSecret)
	if err != nil {
		h.failed(c, userID, "disable 2FA", err)
		return
	}
	if !disabled {
		changedMeanwhile(c)
		return
	}

	idStr := userID.String()
	h.audit.LogSuccess(c, "disable_totp", "profile", &idStr, "")

	c.JSON(http.StatusOK, model.NewDataResponse(map[string]string{"message": "2FA disabled successfully"}))
}
