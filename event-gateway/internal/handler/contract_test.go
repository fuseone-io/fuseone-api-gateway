// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"nhooyr.io/websocket"

	"github.com/fuseone/event-gateway/internal/metrics"
	egmw "github.com/fuseone/event-gateway/internal/middleware"
	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/stream"
)

// contractProvider answers Publish, and fetches or streams msgs; it
// records the batch size asked for.
type contractProvider struct {
	deliveryProvider
	asked int
}

func (p *contractProvider) Publish(context.Context, string, stream.PublishRequest) (*stream.PublishResponse, error) {
	return &stream.PublishResponse{Partition: 1, Offset: 9, Timestamp: time.Date(2026, 12, 28, 10, 0, 0, 250e6, time.UTC)}, nil
}

func (p *contractProvider) FetchOnce(ctx context.Context, topic, group, reset string, max int, timeout time.Duration) (*stream.Batch, error) {
	p.asked = max
	return p.deliveryProvider.FetchOnce(ctx, topic, group, reset, max, timeout)
}

var stamp = time.Date(2026, 12, 28, 10, 0, 0, 5e6, time.UTC)

// mixed holds a JSON value, a text value, bytes and no value.
func mixed() []stream.Message {
	return []stream.Message{
		{Value: []byte(`{"n":0}`), Offset: 0, Timestamp: stamp},
		{Value: []byte("plain"), Offset: 1, Timestamp: stamp},
		{Value: []byte{0xff, 0xfe}, Offset: 2, Timestamp: stamp},
		{Key: []byte("tombstone"), Offset: 3, Timestamp: stamp},
	}
}

// wantMixed checks the messages of mixed() as a protocol carried them.
func wantMixed(t *testing.T, got []map[string]json.RawMessage) {
	t.Helper()
	want := []struct{ value, encoding string }{
		{`{"n":0}`, ""}, {`"cGxhaW4="`, `"base64"`}, {`"//4="`, `"base64"`}, {`null`, ""},
	}
	if len(got) != len(want) {
		t.Fatalf("%d messages, want %d", len(got), len(want))
	}
	for i, w := range want {
		if string(got[i]["value"]) != w.value || string(got[i]["encoding"]) != w.encoding {
			t.Errorf("message %d: value %s encoding %s, want %s %s", i, got[i]["value"], got[i]["encoding"], w.value, w.encoding)
		}
		if string(got[i]["timestamp"]) != `"2026-12-28T10:00:00.005Z"` {
			t.Errorf("message %d: timestamp %s", i, got[i]["timestamp"])
		}
		if string(got[i]["offset"]) != string(rune('0'+i)) || string(got[i]["partition"]) != "0" {
			t.Errorf("message %d: partition %s offset %s", i, got[i]["partition"], got[i]["offset"])
		}
	}
}

func errorOf(t *testing.T, rec *httptest.ResponseRecorder) (code, message string) {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q, body %s", ct, rec.Body)
	}
	var body struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error.Code == "" {
		t.Fatalf("not a JSON error: %s", rec.Body)
	}
	return body.Error.Code, body.Error.Message
}

func TestRESTConsumeCarriesValuesAsJSON(t *testing.T) {
	p := &contractProvider{deliveryProvider: deliveryProvider{acks: &acks{}, msgs: mixed()}}
	rec := httptest.NewRecorder()
	NewConsumeHandler(metrics.NewCollector(), 1000, zap.NewNop()).Handle(rec, deliveryRequest(t, http.MethodPost, `{"group_id":"g"}`, p))
	var body struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	wantMixed(t, body.Data)
	if p.asked != 100 {
		t.Fatalf("fetched up to %d, want the default 100", p.asked)
	}
}

// max_messages sets the batch, up to the configured limit; timeout_ms
// waits at most 30 s.
func TestRESTConsumeMaxMessages(t *testing.T) {
	for body, want := range map[string]int{
		`{"group_id":"g","max_messages":1}`:   1,
		`{"group_id":"g","max_messages":500}`: 500,
		`{"group_id":"g","max_messages":0}`:   100,
	} {
		p := &contractProvider{deliveryProvider: deliveryProvider{acks: &acks{}}}
		rec := httptest.NewRecorder()
		NewConsumeHandler(metrics.NewCollector(), 500, zap.NewNop()).Handle(rec, deliveryRequest(t, http.MethodPost, body, p))
		if rec.Code != http.StatusOK || p.asked != want {
			t.Errorf("%s: HTTP %d, fetched up to %d, want %d", body, rec.Code, p.asked, want)
		}
	}
	for body, says := range map[string]string{
		`{"group_id":"g","max_messages":501}`: "max_messages must be between 1 and 500",
		`{"group_id":"g","max_messages":-1}`:  "max_messages must be between 1 and 500",
		`{"group_id":"g","timeout_ms":30001}`: "timeout_ms must be at most 30000",
	} {
		p := &contractProvider{deliveryProvider: deliveryProvider{acks: &acks{}}}
		rec := httptest.NewRecorder()
		NewConsumeHandler(metrics.NewCollector(), 500, zap.NewNop()).Handle(rec, deliveryRequest(t, http.MethodPost, body, p))
		if code, msg := errorOf(t, rec); rec.Code != http.StatusBadRequest || code != "invalid_request" || msg != says {
			t.Errorf("%s: HTTP %d %s %q", body, rec.Code, code, msg)
		}
	}
}

func TestSSECarriesValuesAsJSON(t *testing.T) {
	p := &deliveryProvider{acks: &acks{}, msgs: mixed()}
	rec := httptest.NewRecorder()
	sse().Handle(rec, deliveryRequest(t, http.MethodGet, "", p))
	var got []map[string]json.RawMessage
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			var m map[string]json.RawMessage
			if err := json.Unmarshal([]byte(data), &m); err != nil {
				t.Fatalf("data %q: %v", data, err)
			}
			got = append(got, m)
		}
	}
	wantMixed(t, got)
}

func TestWebSocketCarriesValuesAsJSON(t *testing.T) {
	p := &deliveryProvider{acks: &acks{}, msgs: mixed()}
	// The session only reads: publishing needs neither the lookup nor the validator.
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
	var got []map[string]json.RawMessage
	for len(got) < 4 {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("after %d messages: %v", len(got), err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		if string(m["type"]) == `"message"` {
			got = append(got, m)
		}
	}
	wantMixed(t, got)
}

func produce(t *testing.T, h *ProduceHandler, body string, enabled bool) *httptest.ResponseRecorder {
	t.Helper()
	p := &contractProvider{}
	r := deliveryRequest(t, http.MethodPost, body, p)
	egmw.EventAPIFromContext(r.Context()).RestProduce = enabled
	rec := httptest.NewRecorder()
	h.Handle(rec, r)
	return rec
}

// Produce answers JSON errors, refuses bodies over the limit with 413, and
// stamps its answer in milliseconds.
func TestProduceContract(t *testing.T) {
	h := NewProduceHandler(metrics.NewCollector(), nil, 64)
	rec := produce(t, h, `{"value":{"a":1}}`, true)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"timestamp":"2026-12-28T10:00:00.250Z"`) {
		t.Fatalf("produce: %d %s", rec.Code, rec.Body)
	}
	for name, tc := range map[string]struct {
		body    string
		enabled bool
		status  int
		code    string
	}{
		"off":          {`{"value":1}`, false, http.StatusForbidden, "forbidden"},
		"not JSON":     {`{"value":`, true, http.StatusBadRequest, "invalid_request"},
		"no value":     {`{"key":"k"}`, true, http.StatusBadRequest, "invalid_request"},
		"over limit":   {`{"value":"` + strings.Repeat("x", 64) + `"}`, true, http.StatusRequestEntityTooLarge, "payload_too_large"},
		"quote in err": {`{"value":1} {"x"`, true, http.StatusBadRequest, "invalid_request"},
	} {
		rec := produce(t, h, tc.body, tc.enabled)
		if code, _ := errorOf(t, rec); rec.Code != tc.status || code != tc.code {
			t.Errorf("%s: HTTP %d %s, want %d %s", name, rec.Code, code, tc.status, tc.code)
		}
	}
}

// An operational error says what failed, in the same JSON.
func TestReloadErrorIsJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	NewReloadHandler(func() error { return errors.New("db down") }, func() int { return 0 }).
		Handle(rec, httptest.NewRequest(http.MethodPost, "/internal/reload", nil))
	if code, msg := errorOf(t, rec); rec.Code != http.StatusInternalServerError || code != "internal_error" || msg != "reload failed: db down" {
		t.Fatalf("HTTP %d %s %q", rec.Code, code, msg)
	}
}

// publishOnly keeps its stream open with nothing to read, and stores
// each message at partition 0, offset 0.
type publishOnly struct{ deliveryProvider }

func (publishOnly) Subscribe(context.Context, string, string, string) (<-chan stream.Message, io.Closer, error) {
	return make(chan stream.Message), stream.NewCloser(func() {}), nil
}

// The embedded provider's would end the stream.
func (p publishOnly) SubscribeSession(ctx context.Context, topic, group, reset string) (<-chan stream.Message, io.Closer, error) {
	return p.Subscribe(ctx, topic, group, reset)
}

// oneAPI is the Event API in force for a publish.
type oneAPI struct {
	api *repository.EventApiWithConnection
}

func (o oneAPI) GetBySlug(slug string) (*repository.EventApiWithConnection, bool) {
	return o.api, slug == o.api.Slug
}

func (publishOnly) Publish(context.Context, string, stream.PublishRequest) (*stream.PublishResponse, error) {
	return &stream.PublishResponse{Timestamp: time.Date(2026, 12, 28, 10, 0, 0, 250e6, time.UTC)}, nil
}

// A publish answers its partition and offset, 0 included.
func TestWebSocketPublishedFrame(t *testing.T) {
	p := &publishOnly{}
	api := egmw.EventAPIFromContext(deliveryRequest(t, http.MethodGet, "", p).Context())
	api.Slug, api.WebsocketEnabled, api.WebsocketPublish = "orders", true, true
	h := NewWebSocketHandler(oneAPI{api}, metrics.NewCollector(), allowAll{}, nil, 1<<20, zap.NewNop())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	for _, frame := range []string{`{"action":"publish"}`, `{"action":"publish","value":{"a":1}}`} {
		if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for len(got) < 2 {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), `"connected"`) {
			got = append(got, strings.TrimSpace(string(data)))
		}
	}
	if got[0] != `{"type":"error","message":"value is required"}` ||
		got[1] != `{"type":"published","partition":0,"offset":0,"timestamp":"2026-12-28T10:00:00.250Z"}` {
		t.Fatalf("frames %q", got)
	}
}
