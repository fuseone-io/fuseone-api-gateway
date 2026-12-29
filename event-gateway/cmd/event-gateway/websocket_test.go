// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"

	"github.com/fuseone/event-gateway/internal/model"
	"github.com/fuseone/event-gateway/internal/repository"
)

const testWSLimit = 4096

// change replaces an Event API with an edited copy, as a reload does.
func (f *fixture) change(slug string, edit func(*repository.EventApiWithConnection)) {
	f.apis.mu.Lock()
	defer f.apis.mu.Unlock()
	next := *f.apis.apis[slug]
	edit(&next)
	f.apis.apis[slug] = &next
}

type dialOpts struct {
	query  string
	origin string
}

func (f *fixture) dialWith(t *testing.T, c caller, slug string, o dialOpts) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	url := "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/topics/" + slug + "/ws" + o.query
	h := c.header()
	if o.origin != "" {
		h.Set("Origin", o.origin)
	}
	conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: h})
	if conn != nil {
		t.Cleanup(func() { conn.CloseNow() })
	}
	return conn, resp, err
}

func status(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

func send(t *testing.T, conn *websocket.Conn, msg any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, conn, msg); err != nil {
		t.Fatal(err)
	}
}

func publishValue(t *testing.T, conn *websocket.Conn, value string) {
	t.Helper()
	send(t, conn, map[string]any{"action": "publish", "value": json.RawMessage(value)})
}

// Publishing on the WebSocket needs its own switch, checked on each frame
// against the Event API in force; REST produce does not matter.
func TestWebSocketPublishSwitch(t *testing.T) {
	f := newFixture(t)
	f.change("open", func(a *repository.EventApiWithConnection) { a.RestProduce = false })

	conn, _, err := f.dial(t, anonymous, "open")
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, conn, "connected")
	publish(t, conn)
	readUntil(t, conn, "published")

	f.change("open", func(a *repository.EventApiWithConnection) { a.WebsocketPublish = false })
	publish(t, conn)
	if m := readUntil(t, conn, "error"); !strings.Contains(m.Message, "publishing is not enabled") {
		t.Fatalf("refusal %q", m.Message)
	}
	send(t, conn, map[string]string{"action": "ping"})
	readUntil(t, conn, "pong")
	if n := f.provider.count(); n != 1 {
		t.Fatalf("%d published, want 1", n)
	}

	// A session that only publishes is refused before the upgrade.
	_, resp, err := f.dialWith(t, anonymous, "open", dialOpts{query: "?mode=publish"})
	if err == nil || status(resp) != http.StatusForbidden {
		t.Fatalf("publish-only session with publishing off: %d (%v)", status(resp), err)
	}
}

// A publish follows the REST produce rules: a value is required, and the
// active schema validates it.
func TestWebSocketPublishValidatesTheSchema(t *testing.T) {
	f := newFixture(t)
	f.change("open", func(a *repository.EventApiWithConnection) { a.SchemaValidation = true })
	if err := f.schemas.Store(f.open.ID, json.RawMessage(`{"type":"object","required":["n"],"properties":{"n":{"type":"integer"}}}`)); err != nil {
		t.Fatal(err)
	}
	conn, _, err := f.dial(t, anonymous, "open")
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, conn, "connected")

	publishValue(t, conn, `{"n":"two"}`)
	if m := readUntil(t, conn, "error"); !strings.Contains(m.Message, "schema validation failed") {
		t.Fatalf("schema failure %q", m.Message)
	}
	send(t, conn, map[string]string{"action": "publish"})
	if m := readUntil(t, conn, "error"); !strings.Contains(m.Message, "value is required") {
		t.Fatalf("missing value %q", m.Message)
	}
	if n := f.provider.count(); n != 0 {
		t.Fatalf("%d published, want 0", n)
	}
	publishValue(t, conn, `{"n":2}`)
	readUntil(t, conn, "published")

	// REST produce answers the same schema failure.
	resp := f.do(t, anonymous, http.MethodPost, "/topics/open/produce", `{"value":{"n":"two"}}`)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("REST produce: %d", resp.StatusCode)
	}
}

// mode=publish opens no consumer, and asks for the right to produce
// instead of the right to stream.
func TestWebSocketPublishOnlySession(t *testing.T) {
	f := newFixture(t)
	f.access.Load([]model.EventApiPermission{
		{ID: uuid.New(), EventApiID: f.orders.ID, ConsumerName: "alice", CanProduce: true, CanStream: true},
		{ID: uuid.New(), EventApiID: f.orders.ID, ConsumerName: "bob", CanConsume: true},
		{ID: uuid.New(), EventApiID: f.orders.ID, ConsumerName: "dave", CanProduce: true},
	})
	dave := caller{key: true, consumer: "dave"}

	if _, resp, err := f.dial(t, dave, "orders"); err == nil || status(resp) != http.StatusForbidden {
		t.Fatalf("dave subscribing: %d (%v)", status(resp), err)
	}
	if _, resp, err := f.dialWith(t, bob, "orders", dialOpts{query: "?mode=publish"}); err == nil || status(resp) != http.StatusForbidden {
		t.Fatalf("bob publishing: %d (%v)", status(resp), err)
	}
	if _, resp, err := f.dialWith(t, dave, "orders", dialOpts{query: "?mode=listen"}); err == nil || status(resp) != http.StatusBadRequest {
		t.Fatalf("unknown mode: %d (%v)", status(resp), err)
	}

	conn, _, err := f.dialWith(t, dave, "orders", dialOpts{query: "?mode=publish"})
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, conn, "connected")
	publish(t, conn)
	readUntil(t, conn, "published")
	if n := f.provider.subscriptions(); n != 0 {
		t.Fatalf("a publish-only session opened %d consumers", n)
	}
	if n := f.provider.count(); n != 1 {
		t.Fatalf("%d published, want 1", n)
	}

	// The produce right is still checked on each frame.
	f.access.Load([]model.EventApiPermission{
		{ID: uuid.New(), EventApiID: f.orders.ID, ConsumerName: "dave", CanConsume: true},
	})
	publish(t, conn)
	if m := readUntil(t, conn, "error"); !strings.Contains(m.Message, "produce not permitted") {
		t.Fatalf("refusal %q", m.Message)
	}
}

// Browsers are held to the Event API's origins and the gateway's own;
// clients that send no Origin are not browsers.
func TestWebSocketOrigins(t *testing.T) {
	f := newFixture(t)
	f.change("open", func(a *repository.EventApiWithConnection) {
		a.WebsocketAllowedOrigins = []string{"https://app.example.com", "http://localhost:3000"}
	})
	self := f.srv.URL // the Host the client dialled, as fuseone-gw passes it
	for _, tc := range []struct {
		slug, origin string
		want         int
	}{
		{"open", "", http.StatusSwitchingProtocols},
		{"open", "https://app.example.com", http.StatusSwitchingProtocols},
		{"open", "https://APP.example.com", http.StatusSwitchingProtocols},
		{"open", "http://localhost:3000", http.StatusSwitchingProtocols},
		{"open", self, http.StatusSwitchingProtocols},
		{"open", "https://evil.example.com", http.StatusForbidden},
		{"open", "http://app.example.com", http.StatusForbidden},
		{"open", "https://app.example.com:8443", http.StatusForbidden},
		{"open", "null", http.StatusForbidden},
		// Without a list only the gateway's own origin.
		{"orders", self, http.StatusSwitchingProtocols},
		{"orders", "https://app.example.com", http.StatusForbidden},
	} {
		c := anonymous
		if tc.slug == "orders" {
			c = alice
		}
		conn, resp, err := f.dialWith(t, c, tc.slug, dialOpts{origin: tc.origin})
		if status(resp) != tc.want {
			t.Errorf("%s from %q: %d (%v), want %d", tc.slug, tc.origin, status(resp), err, tc.want)
		}
		if conn != nil {
			conn.CloseNow()
		}
	}
}

// A frame over the limit ends the session with 1009.
func TestWebSocketFrameLimit(t *testing.T) {
	f := newFixture(t)
	conn, _, err := f.dial(t, anonymous, "open")
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, conn, "connected")
	publishValue(t, conn, `"`+strings.Repeat("a", testWSLimit-64)+`"`)
	readUntil(t, conn, "published")

	publishValue(t, conn, `"`+strings.Repeat("a", testWSLimit)+`"`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, _, err := conn.Read(ctx)
		if err == nil {
			continue
		}
		if got := websocket.CloseStatus(err); got != websocket.StatusMessageTooBig {
			t.Fatalf("close status %d (%v), want %d", got, err, websocket.StatusMessageTooBig)
		}
		break
	}
	if n := f.provider.count(); n != 1 {
		t.Fatalf("%d published, want 1", n)
	}
}

// Publish uses the same configuration snapshot as the checks on that message.
func TestWebSocketPublishAfterDestinationChange(t *testing.T) {
	for _, query := range []string{"", "?mode=publish"} {
		t.Run("ws"+query, func(t *testing.T) {
			f := newFixture(t)
			conn, _, err := f.dialWith(t, anonymous, "open", dialOpts{query: query})
			if err != nil {
				t.Fatal(err)
			}
			readUntil(t, conn, "connected")
			next := &fakeProvider{}
			f.change("open", func(a *repository.EventApiWithConnection) {
				a.KafkaConnectionID = uuid.New()
				a.Connection.ID = a.KafkaConnectionID
				a.TopicName = "orders.v2"
				a.Provider = next
			})
			publish(t, conn)
			readUntil(t, conn, "published")
			if old, current := f.provider.count(), next.count(); old != 0 || current != 1 {
				t.Fatalf("published to old provider %d times and new provider %d times", old, current)
			}
			next.mu.Lock()
			defer next.mu.Unlock()
			if next.lastTopic != "orders.v2" {
				t.Fatalf("published to topic %q", next.lastTopic)
			}
		})
	}
}

func TestWebSocketModeMustBeUniqueAndNonempty(t *testing.T) {
	f := newFixture(t)
	for _, query := range []string{"?mode=", "?mode=publish&mode=listen"} {
		conn, resp, err := f.dialWith(t, anonymous, "open", dialOpts{query: query})
		if conn != nil {
			conn.CloseNow()
		}
		if err == nil || status(resp) != http.StatusBadRequest {
			t.Errorf("%s got %d, want 400", query, status(resp))
		}
	}
}
