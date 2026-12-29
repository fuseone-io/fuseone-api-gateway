// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"errors"
	"net/http"

	egmw "github.com/fuseone/event-gateway/internal/middleware"
	"github.com/fuseone/event-gateway/internal/service"
	"github.com/fuseone/event-gateway/internal/stream"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

type ConsumerGroupsHandler struct {
	configMgr *service.ConfigManager
	logger    *zap.Logger
}

func NewConsumerGroupsHandler(configMgr *service.ConfigManager, logger *zap.Logger) *ConsumerGroupsHandler {
	return &ConsumerGroupsHandler{
		configMgr: configMgr,
		logger:    logger,
	}
}

// List returns all consumer groups matching the Event API's prefix.
func (h *ConsumerGroupsHandler) List(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		egmw.WriteError(w, http.StatusBadRequest, "invalid event api id")
		return
	}

	api, ok := h.configMgr.GetByID(id)
	if !ok {
		egmw.WriteError(w, http.StatusNotFound, "event api not found")
		return
	}

	groups, err := api.Provider.ListGroups(r.Context(), api.TopicName, api.ConsumerGroupPrefix)
	if err != nil {
		if errors.Is(err, stream.ErrNotSupported) {
			egmw.WriteError(w, http.StatusNotImplemented, "consumer groups not supported for this provider")
			return
		}
		h.logger.Error("list consumer groups", zap.Error(err))
		egmw.WriteError(w, http.StatusBadGateway, "failed to list consumer groups")
		return
	}

	if groups == nil {
		groups = []stream.GroupInfo{} // an empty list, not null
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"data": groups})
}

// Describe returns detailed info about a specific consumer group.
func (h *ConsumerGroupsHandler) Describe(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		egmw.WriteError(w, http.StatusBadRequest, "invalid event api id")
		return
	}

	groupID := chi.URLParam(r, "groupId")
	if groupID == "" {
		egmw.WriteError(w, http.StatusBadRequest, "group_id is required")
		return
	}

	api, ok := h.configMgr.GetByID(id)
	if !ok {
		egmw.WriteError(w, http.StatusNotFound, "event api not found")
		return
	}

	info, err := api.Provider.DescribeGroup(r.Context(), api.TopicName, groupID)
	if err != nil {
		if errors.Is(err, stream.ErrNotSupported) {
			egmw.WriteError(w, http.StatusNotImplemented, "consumer group describe not supported for this provider")
			return
		}
		if errors.Is(err, stream.ErrGroupNotFound) {
			egmw.WriteError(w, http.StatusNotFound, "consumer group not found")
			return
		}
		h.logger.Error("describe consumer group", zap.Error(err))
		egmw.WriteError(w, http.StatusBadGateway, "failed to describe consumer group")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"data": info})
}

// ResetOffsets resets the consumer group offsets for the event API's topic.
func (h *ConsumerGroupsHandler) ResetOffsets(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		egmw.WriteError(w, http.StatusBadRequest, "invalid event api id")
		return
	}

	groupID := chi.URLParam(r, "groupId")
	if groupID == "" {
		egmw.WriteError(w, http.StatusBadRequest, "group_id is required")
		return
	}

	var req struct {
		Strategy string `json:"strategy"` // "earliest" or "latest"
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		egmw.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Strategy == "" {
		req.Strategy = "latest"
	}

	api, ok := h.configMgr.GetByID(id)
	if !ok {
		egmw.WriteError(w, http.StatusNotFound, "event api not found")
		return
	}

	if err := api.Provider.ResetGroup(r.Context(), api.TopicName, groupID, req.Strategy); err != nil {
		if errors.Is(err, stream.ErrNotSupported) {
			egmw.WriteError(w, http.StatusNotImplemented, "group reset not supported for this provider")
			return
		}
		if errors.Is(err, stream.ErrGroupOfOtherSubject) {
			egmw.WriteError(w, http.StatusConflict, stream.ErrGroupOfOtherSubject.Error())
			return
		}
		h.logger.Error("reset offsets", zap.Error(err))
		egmw.WriteError(w, http.StatusBadGateway, "failed to reset offsets: "+err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
}
