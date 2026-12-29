// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/fuseone/event-gateway/internal/metrics"
	egmw "github.com/fuseone/event-gateway/internal/middleware"
	"github.com/fuseone/event-gateway/internal/schema"
	"github.com/fuseone/event-gateway/internal/stream"
	"go.opentelemetry.io/otel/trace"
)

type ProduceHandler struct {
	collector *metrics.Collector
	validator *schema.Validator
	maxBody   int64
}

// NewProduceHandler refuses request bodies over maxBody bytes.
func NewProduceHandler(collector *metrics.Collector, validator *schema.Validator, maxBody int64) *ProduceHandler {
	return &ProduceHandler{collector: collector, validator: validator, maxBody: maxBody}
}

type produceRequest struct {
	Key     *string           `json:"key,omitempty"`
	Value   json.RawMessage   `json:"value"`
	Headers map[string]string `json:"headers,omitempty"`
}

func (h *ProduceHandler) Handle(w http.ResponseWriter, r *http.Request) {
	eventAPI := egmw.EventAPIFromContext(r.Context())
	if eventAPI == nil {
		egmw.WriteError(w, http.StatusInternalServerError, "event api not resolved")
		return
	}

	if !eventAPI.RestProduce {
		egmw.WriteError(w, http.StatusForbidden, "REST produce is not enabled for this event API")
		return
	}

	var req produceRequest
	if !readMessageRequest(w, r, h.maxBody, &req) {
		return
	}

	if len(req.Value) == 0 {
		egmw.WriteError(w, http.StatusBadRequest, "value is required")
		return
	}

	// Schema validation (if enabled for this Event API)
	if eventAPI.SchemaValidation {
		if err := h.validator.Validate(eventAPI.ID, req.Value); err != nil {
			egmw.WriteError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
	}

	ctr := h.collector.For(eventAPI.ID)
	ctx, span := brokerSpan(r.Context(), eventAPI, "send", trace.SpanKindProducer)
	start := time.Now()

	resp, err := eventAPI.Provider.Publish(ctx, eventAPI.TopicName, stream.PublishRequest{
		Key:     req.Key,
		Value:   req.Value,
		Headers: req.Headers,
	})
	ctr.ProduceLatency.Observe(time.Since(start))
	ctr.ProduceTotal.Add(1)
	endSpan(span, err)

	if err != nil {
		ctr.ProduceErrors.Add(1)
		ctr.PublishErrors.Add(1)
		egmw.WriteError(w, http.StatusBadGateway, "produce failed: "+err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"data": map[string]interface{}{
			"partition": resp.Partition,
			"offset":    resp.Offset,
			"timestamp": stream.FormatTime(resp.Timestamp),
		},
	})
}
