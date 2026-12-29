// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"net/http"
)

// ReloadHandler reloads the configuration on request, as a notification
// does.
type ReloadHandler struct {
	reload func() error
	count  func() int
}

// NewReloadHandler takes the reload, and the count of routable Event APIs
// for the answer.
func NewReloadHandler(reload func() error, count func() int) *ReloadHandler {
	return &ReloadHandler{reload: reload, count: count}
}

func (h *ReloadHandler) Handle(w http.ResponseWriter, r *http.Request) {
	if err := h.reload(); err != nil {
		http.Error(w, `{"error":"reload failed: `+err.Error()+`"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":     "reloaded",
		"event_apis": h.count(),
	})
}
