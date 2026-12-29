// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"

	"github.com/fuseone/event-gateway/internal/metrics"
	egmw "github.com/fuseone/event-gateway/internal/middleware"
)

type MetricsHandler struct {
	collector *metrics.Collector
}

func NewMetricsHandler(collector *metrics.Collector) *MetricsHandler {
	return &MetricsHandler{collector: collector}
}

func (h *MetricsHandler) Handle(w http.ResponseWriter, r *http.Request) {
	data, err := h.collector.SnapshotJSON()
	if err != nil {
		egmw.WriteError(w, http.StatusInternalServerError, "marshal metrics")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}
