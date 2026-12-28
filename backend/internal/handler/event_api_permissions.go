// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

type EventApiPermissionHandler struct {
	repo        *repository.EventApiPermissionRepository
	auditLogger *middleware.AuditLogger
}

func NewEventApiPermissionHandler(repo *repository.EventApiPermissionRepository, auditLogger *middleware.AuditLogger) *EventApiPermissionHandler {
	return &EventApiPermissionHandler{repo: repo, auditLogger: auditLogger}
}

func (h *EventApiPermissionHandler) List(c *gin.Context) {
	eventApiID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid event api ID"}})
		return
	}

	items, err := h.repo.List(c.Request.Context(), eventApiID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	if items == nil {
		items = []model.EventApiPermission{}
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

type upsertPermissionRequest struct {
	ConsumerName string `json:"consumer_name" binding:"required"`
	CanProduce   *bool  `json:"can_produce"`
	CanConsume   *bool  `json:"can_consume"`
	CanStream    *bool  `json:"can_stream"`
	// Accepted before but never enforced: refused, see Upsert.
	RateLimit     json.RawMessage `json:"rate_limit"`
	RateWindowSec json.RawMessage `json:"rate_window_sec"`
}

// consumerNameRe is a consumer's username on the API Gateway: a rule with
// any other name could never match.
var consumerNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`)

func (h *EventApiPermissionHandler) Upsert(c *gin.Context) {
	eventApiID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid event api ID"}})
		return
	}

	var req upsertPermissionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	if req.RateLimit != nil || req.RateWindowSec != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "access rules have no rate limit: add a limit-count plugin to the Event API's plugins (key consumer_name for one limit per consumer)"}})
		return
	}
	if !consumerNameRe.MatchString(req.ConsumerName) {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "consumer_name must be a consumer's username: 1 to 100 letters, digits, '_' or '-'"}})
		return
	}

	perm := &model.EventApiPermission{
		EventApiID:   eventApiID,
		ConsumerName: req.ConsumerName,
		CanProduce:   boolDefault(req.CanProduce, false),
		CanConsume:   boolDefault(req.CanConsume, false),
		CanStream:    boolDefault(req.CanStream, false),
	}

	if err := h.repo.Upsert(c.Request.Context(), perm); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"message": "event api not found"}})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}

	idStr := perm.ID.String()
	h.auditLogger.LogSuccess(c, "upsert", "event_api_permission", &idStr, "")
	c.JSON(http.StatusOK, gin.H{"data": perm})
}

func (h *EventApiPermissionHandler) Delete(c *gin.Context) {
	eventApiID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid event api ID"}})
		return
	}
	permID, err := uuid.Parse(c.Param("permId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid permission ID"}})
		return
	}

	deleted, err := h.repo.Delete(c.Request.Context(), eventApiID, permID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	if !deleted {
		c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"message": "permission not found"}})
		return
	}

	idStr := permID.String()
	h.auditLogger.LogSuccess(c, "delete", "event_api_permission", &idStr, "")
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"message": "deleted"}})
}
