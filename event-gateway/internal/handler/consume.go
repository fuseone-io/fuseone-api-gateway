// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/fuseone/event-gateway/internal/metrics"
	egmw "github.com/fuseone/event-gateway/internal/middleware"
	"github.com/fuseone/event-gateway/internal/stream"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

// commitTimeout bounds the commit after a response, which a client that
// left right after reading does not cancel.
const commitTimeout = 5 * time.Second

// defaultConsumeMessages is the batch a call without max_messages gets.
const defaultConsumeMessages = 100

// maxConsumeWaitMs bounds how long a call waits for messages.
const maxConsumeWaitMs = 30000

// maxConsumeBody bounds a consume request, a small JSON object.
const maxConsumeBody = 64 << 10

type ConsumeHandler struct {
	collector   *metrics.Collector
	maxMessages int
	logger      *zap.Logger
}

// NewConsumeHandler returns up to maxMessages messages a call.
func NewConsumeHandler(collector *metrics.Collector, maxMessages int, logger *zap.Logger) *ConsumeHandler {
	return &ConsumeHandler{collector: collector, maxMessages: maxMessages, logger: logger}
}

type consumeRequest struct {
	GroupID     string `json:"group_id"`
	MaxMessages int    `json:"max_messages,omitempty"`
	TimeoutMs   int    `json:"timeout_ms,omitempty"`
}

func (h *ConsumeHandler) Handle(w http.ResponseWriter, r *http.Request) {
	eventAPI := egmw.EventAPIFromContext(r.Context())
	if eventAPI == nil {
		egmw.WriteError(w, http.StatusInternalServerError, "event api not resolved")
		return
	}

	if !eventAPI.RestConsume {
		egmw.WriteError(w, http.StatusForbidden, "REST consume is not enabled for this event API")
		return
	}

	var req consumeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxConsumeBody)).Decode(&req); err != nil {
		egmw.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.GroupID == "" {
		egmw.WriteError(w, http.StatusBadRequest, "group_id is required")
		return
	}

	maxMessages := req.MaxMessages
	switch {
	case maxMessages < 0 || maxMessages > h.maxMessages:
		egmw.WriteError(w, http.StatusBadRequest, fmt.Sprintf("max_messages must be between 1 and %d", h.maxMessages))
		return
	case maxMessages == 0:
		maxMessages = min(defaultConsumeMessages, h.maxMessages)
	}

	timeoutMs := req.TimeoutMs
	switch {
	case timeoutMs > maxConsumeWaitMs:
		egmw.WriteError(w, http.StatusBadRequest, fmt.Sprintf("timeout_ms must be at most %d", maxConsumeWaitMs))
		return
	case timeoutMs <= 0:
		timeoutMs = 5000
	}

	groupID := fmt.Sprintf("%s-rest-%s", eventAPI.ConsumerGroupPrefix, req.GroupID)

	ctr := h.collector.For(eventAPI.ID)
	ctx, span := brokerSpan(r.Context(), eventAPI, "receive", trace.SpanKindClient)
	batch, err := eventAPI.Provider.FetchOnce(
		ctx,
		eventAPI.TopicName,
		groupID,
		eventAPI.AutoOffsetReset,
		maxMessages,
		time.Duration(timeoutMs)*time.Millisecond,
	)
	if err == nil {
		span.SetAttributes(attribute.Int("messaging.batch.message_count", len(batch.Messages)))
	}
	endSpan(span, err)
	if err != nil {
		ctr.FetchErrors.Add(1)
		egmw.WriteError(w, http.StatusBadGateway, "consume failed: "+err.Error())
		return
	}
	defer batch.Close()

	messages := make([]stream.WireMessage, len(batch.Messages))
	for i, m := range batch.Messages {
		messages[i] = m.Wire()
	}
	body, err := json.Marshal(map[string]interface{}{
		"data": messages,
	})
	if err != nil {
		egmw.WriteError(w, http.StatusInternalServerError, "encode messages")
		return
	}

	ctr.ConsumeTotal.Add(1)
	ctr.ConsumeMessages.Add(int64(len(messages)))

	// A buffered Write may succeed before the transport reports an error.
	// Flush before committing. This cannot confirm receipt by the client.
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(append(body, '\n')); err != nil {
		return
	}
	if err := deliveryController(w).Flush(); err != nil {
		return
	}
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), commitTimeout)
	defer cancel()
	if err := batch.Commit(commitCtx); err != nil {
		h.logger.Warn("commit consumed messages: the group's next call gets them again",
			zap.String("group_id", groupID), zap.Error(err))
	}
}
