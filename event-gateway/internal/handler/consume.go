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
	"go.uber.org/zap"
)

// commitTimeout bounds the commit after a response, which a client that
// left right after reading does not cancel.
const commitTimeout = 5 * time.Second

type ConsumeHandler struct {
	collector *metrics.Collector
	logger    *zap.Logger
}

func NewConsumeHandler(collector *metrics.Collector, logger *zap.Logger) *ConsumeHandler {
	return &ConsumeHandler{collector: collector, logger: logger}
}

type consumeRequest struct {
	GroupID   string `json:"group_id"`
	MaxBytes  int    `json:"max_bytes,omitempty"`
	TimeoutMs int    `json:"timeout_ms,omitempty"`
}

type consumedMessage struct {
	Key       string            `json:"key"`
	Value     string            `json:"value"`
	Partition int32             `json:"partition"`
	Offset    int64             `json:"offset"`
	Timestamp string            `json:"timestamp"`
	Headers   map[string]string `json:"headers,omitempty"`
}

func (h *ConsumeHandler) Handle(w http.ResponseWriter, r *http.Request) {
	eventAPI := egmw.EventAPIFromContext(r.Context())
	if eventAPI == nil {
		http.Error(w, `{"error":"event api not resolved"}`, http.StatusInternalServerError)
		return
	}

	if !eventAPI.RestConsume {
		http.Error(w, `{"error":"REST consume is not enabled for this event API"}`, http.StatusForbidden)
		return
	}

	var req consumeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}

	if req.GroupID == "" {
		http.Error(w, `{"error":"group_id is required"}`, http.StatusBadRequest)
		return
	}

	groupID := fmt.Sprintf("%s-rest-%s", eventAPI.ConsumerGroupPrefix, req.GroupID)

	timeoutMs := req.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = 5000
	}

	batch, err := eventAPI.Provider.FetchOnce(
		r.Context(),
		eventAPI.TopicName,
		groupID,
		eventAPI.AutoOffsetReset,
		100,
		time.Duration(timeoutMs)*time.Millisecond,
	)
	if err != nil {
		http.Error(w, `{"error":"consume failed: `+err.Error()+`"}`, http.StatusBadGateway)
		return
	}
	defer batch.Close()

	messages := make([]consumedMessage, len(batch.Messages))
	for i, m := range batch.Messages {
		messages[i] = streamMsgToConsumed(m)
	}
	body, err := json.Marshal(map[string]interface{}{
		"data": messages,
	})
	if err != nil {
		http.Error(w, `{"error":"encode messages"}`, http.StatusInternalServerError)
		return
	}

	ctr := h.collector.For(eventAPI.ID)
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

func streamMsgToConsumed(m stream.Message) consumedMessage {
	return consumedMessage{
		Key:       string(m.Key),
		Value:     string(m.Value),
		Partition: m.Partition,
		Offset:    m.Offset,
		Timestamp: m.Timestamp.UTC().Format(time.RFC3339),
		Headers:   m.Headers,
	}
}
