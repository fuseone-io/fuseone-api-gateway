// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
	"nhooyr.io/websocket"

	"github.com/fuseone/event-gateway/internal/metrics"
	egmw "github.com/fuseone/event-gateway/internal/middleware"
	"github.com/fuseone/event-gateway/internal/model"
	"github.com/fuseone/event-gateway/internal/stream"
)

func TestAnonymousJetStreamCleanup(t *testing.T) {
	url := os.Getenv("TEST_NATS_URL")
	if url == "" {
		t.Skip("TEST_NATS_URL not set")
	}
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := nc.JetStream()
	if err != nil {
		t.Fatal(err)
	}
	topic := "orders" + strings.ReplaceAll(uuid.NewString(), "-", "")
	name := strings.ToUpper(topic)
	if _, err := js.AddStream(&nats.StreamConfig{Name: name, Subjects: []string{topic}}); err != nil {
		t.Fatal(err)
	}
	defer js.DeleteStream(name)
	if _, err := js.Publish(topic, []byte("123")); err != nil {
		t.Fatal(err)
	}
	pool := stream.NewProviderPool(stream.Settings{}, zap.NewNop())
	defer pool.Close()
	conn := model.StreamConnection{ID: uuid.New(), ConnectionType: "nats", NATSURLs: []string{url}, NATSJetStream: true}
	p, err := pool.Acquire(conn)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		req := deliveryRequest(t, http.MethodGet, "", p)
		api := egmw.EventAPIFromContext(req.Context())
		api.Connection = conn
		api.TopicName = topic
		api.AutoOffsetReset = "earliest"
		ctx, cancel := context.WithTimeout(req.Context(), 2*time.Second)
		w := &failingWriter{okWrites: 1}
		sse().Handle(w, req.WithContext(ctx))
		if w.body.Len() == 0 {
			cancel()
			t.Fatal("no event received")
		}
		cancel()
	}
	time.Sleep(350 * time.Millisecond)
	n := 0
	for c := range js.Consumers(name) {
		t.Logf("remaining consumer=%s durable=%s inactive threshold=%v", c.Name, c.Config.Durable, c.Config.InactiveThreshold)
		if c.Config.Durable != "" && c.Config.InactiveThreshold == 0 {
			n++
		}
	}
	if n > 0 {
		t.Errorf("%d permanent durables after 3 SSE sessions without group", n)
	}
}

// plainTextWire is how a value that is not JSON goes out: base64, flagged.
const plainTextWire = `"value":"cGxhaW4gdGV4dA==","encoding":"base64"`

func TestSSEDeliversNonJSONValueAsBase64(t *testing.T) {
	a := &acks{}
	m := a.msg(0)
	m.Value = []byte("plain text")
	p := &deliveryProvider{acks: a, msgs: []stream.Message{m, a.msg(1)}}
	w := httptest.NewRecorder()
	sse().Handle(w, deliveryRequest(t, http.MethodGet, "", p))
	if !strings.Contains(w.Body.String(), plainTextWire) {
		t.Errorf("value not delivered as base64: %q", w.Body.String())
	}
	if got := a.acked(); got != "[0 1]" {
		t.Errorf("acknowledged %s, want [0 1]", got)
	}
}

func TestWebSocketDeliversNonJSONValueAsBase64(t *testing.T) {
	a := &acks{}
	m := a.msg(0)
	m.Value = []byte("plain text")
	p := &deliveryProvider{acks: a, msgs: []stream.Message{m, a.msg(1)}}
	h := NewWebSocketHandler(nil, metrics.NewCollector(), allowAll{}, nil, 1<<20, zap.NewNop())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := deliveryRequest(t, http.MethodGet, "", p)
		api := egmw.EventAPIFromContext(req.Context())
		api.WebsocketEnabled = true
		h.Handle(w, r.WithContext(context.WithValue(r.Context(), egmw.CtxKeyEventAPI, api)))
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	var received strings.Builder
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		received.Write(data)
	}
	if !strings.Contains(received.String(), plainTextWire) {
		t.Errorf("value not delivered as base64, frames %s", received.String())
	}
	if got := a.acked(); got != "[0 1]" {
		t.Errorf("acknowledged %s, want [0 1]", got)
	}
}
