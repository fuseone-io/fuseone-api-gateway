// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/fuseone/event-gateway/internal/metrics"
	egmw "github.com/fuseone/event-gateway/internal/middleware"
	"github.com/fuseone/event-gateway/internal/stream"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

// WSInboundMessage is a message received from the WebSocket client.
type WSInboundMessage struct {
	Action  string            `json:"action"`
	Key     *string           `json:"key,omitempty"`
	Value   json.RawMessage   `json:"value,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// WSOutboundMessage is a frame of the session sent to the WebSocket
// client: connected, pong or error. Messages go as wsMessage, publish
// answers as wsPublished.
type WSOutboundMessage struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp,omitempty"`
	Message   string `json:"message,omitempty"`
	Group     string `json:"group,omitempty"`
	Topic     string `json:"topic,omitempty"`
}

// PublishCheck says whether a consumer may produce to an Event API
// (middleware.Access).
type PublishCheck interface {
	Check(api uuid.UUID, consumer string, action egmw.Action) *egmw.Denied
}

// wsMessage is a stream message sent to the WebSocket client: the same
// fields as the other protocols, with its type.
type wsMessage struct {
	Type string `json:"type"`
	stream.WireMessage
}

// wsPublished answers a publish with where the broker stored the message.
type wsPublished struct {
	Type      string `json:"type"`
	Partition int32  `json:"partition"`
	Offset    int64  `json:"offset"`
	Timestamp string `json:"timestamp"`
}

type WebSocketHandler struct {
	collector *metrics.Collector
	access    PublishCheck
	maxFrame  int64
	logger    *zap.Logger
}

// NewWebSocketHandler closes a connection whose client sends a frame over
// maxFrame bytes.
func NewWebSocketHandler(collector *metrics.Collector, access PublishCheck, maxFrame int64, logger *zap.Logger) *WebSocketHandler {
	return &WebSocketHandler{
		collector: collector,
		access:    access,
		maxFrame:  maxFrame,
		logger:    logger,
	}
}

func (h *WebSocketHandler) Handle(w http.ResponseWriter, r *http.Request) {
	eventAPI := egmw.EventAPIFromContext(r.Context())
	if eventAPI == nil {
		egmw.WriteError(w, http.StatusInternalServerError, "event api not resolved")
		return
	}

	if !eventAPI.WebsocketEnabled {
		egmw.WriteError(w, http.StatusForbidden, "WebSocket is not enabled for this event API")
		return
	}

	// Accept WebSocket upgrade
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // APISIX handles CORS/origin checks
	})
	if err != nil {
		h.logger.Error("websocket accept", zap.Error(err))
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(h.maxFrame)

	// Consumer group
	group := r.URL.Query().Get("group")
	sessionID := stream.GenerateSessionID()
	groupID := fmt.Sprintf("%s-ws-%s", eventAPI.ConsumerGroupPrefix, sessionID)
	if group != "" {
		groupID = fmt.Sprintf("%s-ws-%s", eventAPI.ConsumerGroupPrefix, group)
	}

	offsetReset := r.URL.Query().Get("offset")
	if offsetReset == "" {
		offsetReset = eventAPI.AutoOffsetReset
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	ctr := h.collector.For(eventAPI.ID)
	msgCh, closer, err := eventAPI.Provider.Subscribe(ctx, eventAPI.TopicName, groupID, offsetReset)
	if err != nil {
		ctr.SubscribeErrors.Add(1)
		wsjson.Write(r.Context(), conn, WSOutboundMessage{
			Type:    "error",
			Message: "failed to create stream session: " + err.Error(),
		})
		conn.Close(websocket.StatusInternalError, "stream session error")
		return
	}
	defer closer.Close()

	ctr.WSSessions.Add(1)
	ctr.WSActive.Add(1)
	defer ctr.WSActive.Add(-1)

	h.logger.Info("WebSocket session started",
		zap.String("slug", eventAPI.Slug),
		zap.String("topic", eventAPI.TopicName),
		zap.String("group_id", groupID),
	)

	// Send welcome message
	wsjson.Write(ctx, conn, WSOutboundMessage{
		Type:    "connected",
		Message: "WebSocket session established",
		Group:   groupID,
		Topic:   eventAPI.TopicName,
	})

	var wg sync.WaitGroup

	// Writer goroutine — sends stream messages to WebSocket client
	wg.Add(1)
	go func() {
		defer wg.Done()
		h.writeLoop(ctx, cancel, conn, msgCh, ctr)
	}()

	// Reader goroutine — reads WebSocket messages from client (publish + ping)
	h.readLoop(ctx, cancel, conn, eventAPI.ID, egmw.ConsumerFromContext(r.Context()), eventAPI.TopicName, eventAPI.Provider, ctr)

	// Wait for writer to finish
	wg.Wait()

	h.logger.Info("WebSocket session closed",
		zap.String("slug", eventAPI.Slug),
		zap.String("group_id", groupID),
	)

	conn.Close(websocket.StatusNormalClosure, "session ended")
}

// readLoop processes inbound messages from the WebSocket client.
// Each publish is checked against the access rules in force when it arrives.
func (h *WebSocketHandler) readLoop(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn, apiID uuid.UUID, consumer, topic string, provider stream.StreamProvider, ctr *metrics.Counters) {
	defer cancel()

	for {
		var msg WSInboundMessage
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			if ctx.Err() != nil {
				return // Normal shutdown
			}
			h.logger.Debug("websocket read error", zap.Error(err))
			return
		}

		switch msg.Action {
		case "publish":
			if d := h.access.Check(apiID, consumer, egmw.ActionProduce); d != nil {
				wsjson.Write(ctx, conn, WSOutboundMessage{
					Type:    "error",
					Message: "publish refused: " + d.Msg,
				})
				continue
			}
			if len(msg.Value) == 0 {
				wsjson.Write(ctx, conn, WSOutboundMessage{
					Type:    "error",
					Message: "publish refused: value is required",
				})
				continue
			}
			ctr.WSMessagesIn.Add(1)
			var key *string
			if msg.Key != nil {
				k := *msg.Key
				key = &k
			}
			resp, err := provider.Publish(ctx, topic, stream.PublishRequest{
				Key:     key,
				Value:   msg.Value,
				Headers: msg.Headers,
			})
			if err != nil {
				ctr.PublishErrors.Add(1)
				wsjson.Write(ctx, conn, WSOutboundMessage{
					Type:    "error",
					Message: "publish failed: " + err.Error(),
				})
				continue
			}
			wsjson.Write(ctx, conn, wsPublished{
				Type:      "published",
				Partition: resp.Partition,
				Offset:    resp.Offset,
				Timestamp: stream.FormatTime(resp.Timestamp),
			})

		case "ping":
			wsjson.Write(ctx, conn, WSOutboundMessage{
				Type:      "pong",
				Timestamp: stream.FormatTime(time.Now()),
			})

		default:
			wsjson.Write(ctx, conn, WSOutboundMessage{
				Type:    "error",
				Message: fmt.Sprintf("unknown action: %q (supported: publish, ping)", msg.Action),
			})
		}
	}
}

// writeLoop forwards stream messages to the WebSocket client.
func (h *WebSocketHandler) writeLoop(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn, msgCh <-chan stream.Message, ctr *metrics.Counters) {
	defer cancel()

	keepAlive := time.NewTicker(30 * time.Second)
	defer keepAlive.Stop()

	for {
		select {
		case <-ctx.Done():
			return

		case m, ok := <-msgCh:
			if !ok {
				return
			}
			data, err := json.Marshal(wsMessage{Type: "message", WireMessage: m.Wire()})
			if err != nil {
				h.logger.Error("encode websocket message", zap.Error(err))
				return
			}
			if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
				h.logger.Debug("websocket write error", zap.Error(err))
				return
			}
			// Written: the group moves past it.
			m.Ack()
			ctr.WSMessagesOut.Add(1)

		case <-keepAlive.C:
			if err := conn.Ping(ctx); err != nil {
				h.logger.Debug("websocket ping error", zap.Error(err))
				return
			}
		}
	}
}
