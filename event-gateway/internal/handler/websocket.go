// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/fuseone/event-gateway/internal/metrics"
	egmw "github.com/fuseone/event-gateway/internal/middleware"
	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/schema"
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

// PublishCheck says whether a consumer may produce to an Event API
// (middleware.Access).
type PublishCheck interface {
	Check(api uuid.UUID, consumer string, action egmw.Action) *egmw.Denied
}

// WSModePublish is the mode query parameter of a session that only
// publishes: it opens no consumer.
const WSModePublish = "publish"

type WebSocketHandler struct {
	apis            egmw.EventAPILookup
	collector       *metrics.Collector
	access          PublishCheck
	validator       *schema.Validator
	maxMessageBytes int64
	logger          *zap.Logger
}

// NewWebSocketHandler serves the sessions. Each publish is checked against
// the Event API in force when it arrives (apis), like a REST produce.
// maxMessageBytes is the largest message a client may send.
func NewWebSocketHandler(apis egmw.EventAPILookup, collector *metrics.Collector, access PublishCheck, validator *schema.Validator, maxMessageBytes int, logger *zap.Logger) *WebSocketHandler {
	return &WebSocketHandler{
		apis:            apis,
		collector:       collector,
		access:          access,
		validator:       validator,
		maxMessageBytes: int64(maxMessageBytes),
		logger:          logger,
	}
}

// Gate has authenticated fuseone-gw, which sets the public scheme and
// authority before proxying. Browsers serialize origins without default ports.
func originAllowed(r *http.Request, allowed []string) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 || origins[0] == "" {
		return false
	}
	for _, o := range allowed {
		if strings.EqualFold(origins[0], o) {
			return true
		}
	}

	proto, host := r.Header.Values("X-Forwarded-Proto"), r.Header.Values("X-Forwarded-Host")
	if len(proto) > 1 || len(host) > 1 {
		return false
	}
	scheme, authority := "http", r.Host
	if len(proto) == 1 {
		scheme = strings.ToLower(proto[0])
	} else if r.TLS != nil {
		scheme = "https"
	}
	if len(host) == 1 {
		authority = host[0]
	}
	switch scheme {
	case "http":
		authority = strings.TrimSuffix(authority, ":80")
	case "https":
		authority = strings.TrimSuffix(authority, ":443")
	default:
		return false
	}
	return authority != "" && !strings.ContainsAny(authority, ", /?#@") &&
		strings.EqualFold(origins[0], scheme+"://"+authority)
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
	publishOnly := r.URL.Query().Get("mode") == WSModePublish
	if publishOnly && !eventAPI.WebsocketPublish {
		egmw.WriteError(w, http.StatusForbidden, "WebSocket publishing is not enabled for this event API")
		return
	}
	if !originAllowed(r, eventAPI.WebsocketAllowedOrigins) {
		h.logger.Info("websocket origin refused",
			zap.String("slug", eventAPI.Slug), zap.String("origin", r.Header.Get("Origin")))
		egmw.WriteError(w, http.StatusForbidden, "origin not allowed")
		return
	}

	// The origin is checked above, against the Event API's list.
	conn, err := acceptWebSocket(w, r)
	if err != nil {
		h.logger.Error("websocket accept", zap.Error(err))
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(h.maxMessageBytes)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	ctr := h.collector.For(eventAPI.ID)
	// A session that only publishes has no consumer: msgCh stays nil.
	var msgCh <-chan stream.Message
	var groupID string
	if !publishOnly {
		// Without a group, the session has its own, which ends with it.
		group := r.URL.Query().Get("group")
		subscribe := eventAPI.Provider.SubscribeSession
		groupID = fmt.Sprintf("%s-ws-%s", eventAPI.ConsumerGroupPrefix, stream.GenerateSessionID())
		if group != "" {
			subscribe = eventAPI.Provider.Subscribe
			groupID = fmt.Sprintf("%s-ws-%s", eventAPI.ConsumerGroupPrefix, group)
		}
		offsetReset := r.URL.Query().Get("offset")
		if offsetReset == "" {
			offsetReset = eventAPI.AutoOffsetReset
		}
		ch, closer, err := subscribe(ctx, eventAPI.TopicName, groupID, offsetReset)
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
		msgCh = ch
	}

	ctr.WSSessions.Add(1)
	ctr.WSActive.Add(1)
	defer ctr.WSActive.Add(-1)

	h.logger.Info("WebSocket session started",
		zap.String("slug", eventAPI.Slug),
		zap.String("topic", eventAPI.TopicName),
		zap.String("group_id", groupID),
		zap.Bool("publish_only", publishOnly),
	)

	// Send welcome message
	wsjson.Write(ctx, conn, WSOutboundMessage{
		Type:    "connected",
		Message: "WebSocket session established",
		Group:   groupID,
		Topic:   eventAPI.TopicName,
	})

	var wg sync.WaitGroup

	// Writer goroutine — sends stream messages and keepalives
	wg.Add(1)
	go func() {
		defer wg.Done()
		h.writeLoop(ctx, cancel, conn, msgCh, ctr)
	}()

	// Reader goroutine — reads WebSocket messages from client (publish + ping)
	h.readLoop(ctx, cancel, conn, eventAPI, egmw.ConsumerFromContext(r.Context()), ctr)

	// Wait for writer to finish
	wg.Wait()

	h.logger.Info("WebSocket session closed",
		zap.String("slug", eventAPI.Slug),
		zap.String("group_id", groupID),
	)

	conn.Close(websocket.StatusNormalClosure, "session ended")
}

// publishTarget returns the exact configuration checked for this message.
// A reload can change both the provider and the topic during a session.
func (h *WebSocketHandler) publishTarget(api *repository.EventApiWithConnection, consumer string, value json.RawMessage) (*repository.EventApiWithConnection, string) {
	cur, ok := h.apis.GetBySlug(api.Slug)
	if !ok || cur.ID != api.ID || !cur.WebsocketEnabled || !cur.WebsocketPublish {
		return nil, "publishing is not enabled for this event API's WebSocket"
	}
	if d := h.access.Check(cur.ID, consumer, egmw.ActionProduce); d != nil {
		return nil, "publish refused: " + d.Msg
	}
	if len(value) == 0 {
		return nil, "value is required"
	}
	if cur.SchemaValidation {
		if err := h.validator.Validate(cur.ID, value); err != nil {
			return nil, err.Error()
		}
	}
	return cur, ""
}

// readLoop processes inbound messages from the WebSocket client. A message
// over the read limit ends the session with 1009.
func (h *WebSocketHandler) readLoop(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn, api *repository.EventApiWithConnection, consumer string, ctr *metrics.Counters) {
	defer cancel()

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return // Normal shutdown
			}
			h.logger.Debug("websocket read error", zap.Error(err))
			return
		}

		var msg WSInboundMessage
		if err := decodeMessageJSON(data, &msg); err != nil {
			_ = conn.Close(websocket.StatusInvalidFramePayloadData, "invalid JSON message")
			return
		}
		switch msg.Action {
		case "publish":
			target, why := h.publishTarget(api, consumer, msg.Value)
			if why != "" {
				wsjson.Write(ctx, conn, WSOutboundMessage{Type: "error", Message: why})
				continue
			}
			ctr.WSMessagesIn.Add(1)
			resp, err := target.Provider.Publish(ctx, target.TopicName, stream.PublishRequest{
				Key:     msg.Key,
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

// writeLoop forwards stream messages to the WebSocket client, none when
// msgCh is nil, and keeps the connection alive.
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
				// Not acknowledged: it goes back to the group, and nothing
				// after it in its partition is acknowledged.
				h.logger.Error("encode WebSocket message: the session ends",
					zap.String("topic", m.Topic), zap.Int32("partition", m.Partition),
					zap.Int64("offset", m.Offset), zap.Error(err))
				conn.Close(websocket.StatusInternalError, "message encoding failed")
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
