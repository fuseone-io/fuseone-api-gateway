// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/fuseone/event-gateway/internal/metrics"
	egmw "github.com/fuseone/event-gateway/internal/middleware"
	"github.com/fuseone/event-gateway/internal/stream"
	"go.uber.org/zap"
)

type StreamHandler struct {
	collector *metrics.Collector
	logger    *zap.Logger
	keepAlive time.Duration
}

func NewStreamHandler(keepAliveMs int, collector *metrics.Collector, logger *zap.Logger) *StreamHandler {
	if keepAliveMs <= 0 {
		keepAliveMs = 15000
	}
	return &StreamHandler{
		collector: collector,
		logger:    logger,
		keepAlive: time.Duration(keepAliveMs) * time.Millisecond,
	}
}

func (h *StreamHandler) Handle(w http.ResponseWriter, r *http.Request) {
	eventAPI := egmw.EventAPIFromContext(r.Context())
	if eventAPI == nil {
		http.Error(w, `{"error":"event api not resolved"}`, http.StatusInternalServerError)
		return
	}

	if !eventAPI.SSEEnabled {
		http.Error(w, `{"error":"SSE is not enabled for this event API"}`, http.StatusForbidden)
		return
	}

	_, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, `{"error":"streaming not supported"}`, http.StatusInternalServerError)
		return
	}

	// Without a group, the session has its own, which ends with it.
	group := r.URL.Query().Get("group")
	subscribe := eventAPI.Provider.SubscribeSession
	groupID := fmt.Sprintf("%s-sse-%s", eventAPI.ConsumerGroupPrefix, stream.GenerateSessionID())
	if group != "" {
		subscribe = eventAPI.Provider.Subscribe
		groupID = fmt.Sprintf("%s-sse-%s", eventAPI.ConsumerGroupPrefix, group)
	}

	offsetReset := r.URL.Query().Get("offset")
	if offsetReset == "" {
		offsetReset = eventAPI.AutoOffsetReset
	}

	// Only Kafka promises partition order. JetStream may redeliver an
	// unseen lower sequence after a later message.
	var resume lastEvent
	if eventAPI.Connection.ConnectionType != "nats" {
		resume = parseLastEventID(r.Header.Get("Last-Event-ID"))
	}

	msgCh, closer, err := subscribe(r.Context(), eventAPI.TopicName, groupID, offsetReset)
	if err != nil {
		http.Error(w, `{"error":"create consumer: `+err.Error()+`"}`, http.StatusBadGateway)
		return
	}
	defer closer.Close()

	rc := deliveryController(w)
	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // Disable nginx buffering
	if err := rc.Flush(); err != nil {
		return
	}

	ctr := h.collector.For(eventAPI.ID)
	ctr.SSEActive.Add(1)
	defer ctr.SSEActive.Add(-1)

	h.logger.Info("SSE stream started",
		zap.String("slug", eventAPI.Slug),
		zap.String("topic", eventAPI.TopicName),
		zap.String("group_id", groupID),
	)

	keepAlive := time.NewTicker(h.keepAlive)
	defer keepAlive.Stop()

	for {
		select {
		case <-r.Context().Done():
			h.logger.Info("SSE stream closed",
				zap.String("slug", eventAPI.Slug),
				zap.String("group_id", groupID),
			)
			return

		case msg, ok := <-msgCh:
			if !ok {
				return
			}
			if resume.covers(msg) {
				msg.Ack()
				continue
			}
			data, err := formatSSEMessage(msg)
			if err != nil {
				// Not acknowledged: it goes back to the group, and nothing
				// after it in its partition is acknowledged.
				h.logger.Error("encode SSE message: the stream ends",
					zap.String("slug", eventAPI.Slug), zap.Int32("partition", msg.Partition),
					zap.Int64("offset", msg.Offset), zap.Error(err))
				return
			}
			if _, err := fmt.Fprintf(w, "id: %d-%d\nevent: message\ndata: %s\n\n", msg.Partition, msg.Offset, data); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
			// Written: the group moves past it.
			msg.Ack()
			ctr.SSEMessagesSent.Add(1)

		case <-keepAlive.C:
			if _, err := fmt.Fprintf(w, ": keepalive\n\n"); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}

// lastEvent is the event a reconnecting client saw last: "partition-offset",
// the id of each event.
type lastEvent struct {
	partition int32
	offset    int64
	ok        bool
}

func parseLastEventID(id string) lastEvent {
	p, o, found := strings.Cut(id, "-")
	if !found {
		return lastEvent{}
	}
	partition, err1 := strconv.ParseInt(p, 10, 32)
	offset, err2 := strconv.ParseInt(o, 10, 64)
	if err1 != nil || err2 != nil || partition < 0 || offset < 0 {
		return lastEvent{}
	}
	return lastEvent{partition: int32(partition), offset: offset, ok: true}
}

// covers tells a message the client already received: in its last event's
// partition, at or before it. Messages the group committed meanwhile do
// not come again; this skips those written but not yet committed.
func (l lastEvent) covers(m stream.Message) bool {
	return l.ok && m.Offset >= 0 && m.Partition == l.partition && m.Offset <= l.offset
}

func formatSSEMessage(m stream.Message) (string, error) {
	msg := map[string]interface{}{
		"key":       string(m.Key),
		"value":     json.RawMessage(m.Value),
		"partition": m.Partition,
		"offset":    m.Offset,
		"timestamp": m.Timestamp.UTC().Format(time.RFC3339),
	}

	if len(m.Headers) > 0 {
		msg["headers"] = m.Headers
	}

	data, err := json.Marshal(msg)
	return string(data), err
}

// chi's access logger counts writes but its Flush method returns no error.
// Flush the underlying transport and keep all writes on the logger.
func deliveryController(w http.ResponseWriter) *http.ResponseController {
	if ww, ok := w.(chimw.WrapResponseWriter); ok {
		w = ww.Unwrap()
	}
	return http.NewResponseController(w)
}
