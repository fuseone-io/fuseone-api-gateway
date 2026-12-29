// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"nhooyr.io/websocket"

	"github.com/fuseone/event-gateway/internal/metrics"
	egmw "github.com/fuseone/event-gateway/internal/middleware"
	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/stream"
)

// acks records the offsets acknowledged, and commits.
type acks struct {
	mu        sync.Mutex
	offsets   []int64
	committed bool
	closed    bool
}

func (a *acks) msg(offset int64) stream.Message {
	return stream.Message{Value: []byte(fmt.Sprintf(`{"n":%d}`, offset)), Offset: offset, Timestamp: time.Now()}.
		WithAck(func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.offsets = append(a.offsets, offset)
		})
}

func (a *acks) acked() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return fmt.Sprint(a.offsets)
}

// deliveryProvider streams msgs then ends, and fetches them as a batch.
type deliveryProvider struct {
	stream.StreamProvider
	acks *acks
	msgs []stream.Message
}

func (p *deliveryProvider) Subscribe(context.Context, string, string, string) (<-chan stream.Message, io.Closer, error) {
	ch := make(chan stream.Message, len(p.msgs))
	for _, m := range p.msgs {
		ch <- m
	}
	close(ch)
	return ch, stream.NewCloser(func() {}), nil
}

func (p *deliveryProvider) SubscribeSession(ctx context.Context, topic, group, offsetReset string) (<-chan stream.Message, io.Closer, error) {
	return p.Subscribe(ctx, topic, group, offsetReset)
}

func (p *deliveryProvider) FetchOnce(context.Context, string, string, string, int, time.Duration) (*stream.Batch, error) {
	return stream.NewBatch(p.msgs, func(context.Context) error {
		p.acks.mu.Lock()
		defer p.acks.mu.Unlock()
		if p.acks.closed {
			return errors.New("commit after close")
		}
		p.acks.committed = true
		return nil
	}, func() {
		p.acks.mu.Lock()
		defer p.acks.mu.Unlock()
		p.acks.closed = true
	}), nil
}

func deliveryRequest(t *testing.T, method, body string, p stream.StreamProvider) *http.Request {
	t.Helper()
	api := &repository.EventApiWithConnection{Provider: p}
	api.ID = uuid.New()
	api.SSEEnabled, api.RestConsume = true, true
	api.ConsumerGroupPrefix = "fo"
	r := httptest.NewRequest(method, "/orders", strings.NewReader(body))
	return r.WithContext(context.WithValue(r.Context(), egmw.CtxKeyEventAPI, api))
}

// failingWriter accepts the first okWrites writes, then fails.
type failingWriter struct {
	header   http.Header
	okWrites int
	body     bytes.Buffer
}

func (w *failingWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}
func (w *failingWriter) WriteHeader(int) {}
func (w *failingWriter) Flush()          {}
func (w *failingWriter) Write(b []byte) (int, error) {
	if w.okWrites == 0 {
		return 0, errors.New("client gone")
	}
	w.okWrites--
	return w.body.Write(b)
}

func sse() *StreamHandler { return NewStreamHandler(60000, metrics.NewCollector(), zap.NewNop()) }

func TestSSEAcknowledgesWhatItWrote(t *testing.T) {
	a := &acks{}
	p := &deliveryProvider{acks: a, msgs: []stream.Message{a.msg(0), a.msg(1), a.msg(2)}}
	rec := httptest.NewRecorder()
	sse().Handle(rec, deliveryRequest(t, http.MethodGet, "", p))
	if got := a.acked(); got != "[0 1 2]" {
		t.Fatalf("acknowledged %s, want [0 1 2]", got)
	}

	a = &acks{}
	p = &deliveryProvider{acks: a, msgs: []stream.Message{a.msg(0), a.msg(1), a.msg(2)}}
	sse().Handle(&failingWriter{okWrites: 1}, deliveryRequest(t, http.MethodGet, "", p))
	if got := a.acked(); got != "[0]" {
		t.Fatalf("acknowledged %s after the client left, want [0]", got)
	}
}

// A client that reconnects with Last-Event-ID skips what its partition
// already delivered.
func TestSSEResumesAfterLastEventID(t *testing.T) {
	a := &acks{}
	p := &deliveryProvider{acks: a, msgs: []stream.Message{a.msg(0), a.msg(1), a.msg(2)}}
	rec := httptest.NewRecorder()
	r := deliveryRequest(t, http.MethodGet, "", p)
	r.Header.Set("Last-Event-ID", "0-1")
	sse().Handle(rec, r)
	body := rec.Body.String()
	if strings.Contains(body, `"n":0`) || strings.Contains(body, `"n":1`) || !strings.Contains(body, "id: 0-2\n") {
		t.Fatalf("body %q: want only offset 2", body)
	}
	if got := a.acked(); got != "[0 1 2]" {
		t.Fatalf("acknowledged %s, want [0 1 2]", got)
	}
}

func TestRESTConsumeCommitsWhatItReturned(t *testing.T) {
	a := &acks{}
	p := &deliveryProvider{acks: a, msgs: []stream.Message{a.msg(0), a.msg(1)}}
	rec := httptest.NewRecorder()
	NewConsumeHandler(metrics.NewCollector(), 1000, zap.NewNop()).Handle(rec, deliveryRequest(t, http.MethodPost, `{"group_id":"g"}`, p))
	if rec.Code != http.StatusOK || !a.committed || !a.closed {
		t.Fatalf("HTTP %d, committed %v, closed %v", rec.Code, a.committed, a.closed)
	}

	a = &acks{}
	p = &deliveryProvider{acks: a, msgs: []stream.Message{a.msg(0), a.msg(1)}}
	NewConsumeHandler(metrics.NewCollector(), 1000, zap.NewNop()).Handle(&failingWriter{}, deliveryRequest(t, http.MethodPost, `{"group_id":"g"}`, p))
	if a.committed || !a.closed {
		t.Fatalf("a response that was not written committed %v, closed %v", a.committed, a.closed)
	}
}

type allowAll struct{}

func (allowAll) Check(uuid.UUID, string, egmw.Action) *egmw.Denied { return nil }

func TestWebSocketAcknowledgesWhatItWrote(t *testing.T) {
	a := &acks{}
	p := &deliveryProvider{acks: a, msgs: []stream.Message{a.msg(0), a.msg(1), a.msg(2)}}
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
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			break
		}
	}
	if got := a.acked(); got != "[0 1 2]" {
		t.Fatalf("acknowledged %s, want [0 1 2]", got)
	}
}

// Write may only fill a buffer. Flush reports the downstream error.
type failedFlush struct{ *httptest.ResponseRecorder }

func (w failedFlush) FlushError() error {
	if w.Body.Len() != 0 {
		return io.ErrClosedPipe
	}
	return nil
}

func TestDeliveryWaitsForFlush(t *testing.T) {
	a := &acks{}
	p := &deliveryProvider{acks: a, msgs: []stream.Message{a.msg(0)}}
	sse().Handle(failedFlush{httptest.NewRecorder()}, deliveryRequest(t, http.MethodGet, "", p))
	if got := a.acked(); got != "[]" {
		t.Errorf("SSE acknowledged %s on flush failure", got)
	}
	NewConsumeHandler(metrics.NewCollector(), 1000, zap.NewNop()).Handle(failedFlush{httptest.NewRecorder()}, deliveryRequest(t, http.MethodPost, `{"group_id":"g"}`, p))
	if a.committed || !a.closed {
		t.Errorf("REST flush failure committed=%v closed=%v", a.committed, a.closed)
	}
}

func TestSSERedeliveryCanHaveALowerSequence(t *testing.T) {
	a := &acks{}
	p := &deliveryProvider{acks: a, msgs: []stream.Message{a.msg(4), a.msg(2)}}
	r := deliveryRequest(t, http.MethodGet, "", p)
	api := egmw.EventAPIFromContext(r.Context())
	api.Connection.ConnectionType = "nats"
	api.Connection.NATSJetStream = true
	r.Header.Set("Last-Event-ID", "0-3")
	w := httptest.NewRecorder()
	sse().Handle(w, r)
	if !strings.Contains(w.Body.String(), "id: 0-2\n") {
		t.Fatal("missing out-of-order JetStream redelivery")
	}
}

func TestDeliveryWaitsForWrappedFlush(t *testing.T) {
	a := &acks{}
	p := &deliveryProvider{acks: a, msgs: []stream.Message{a.msg(0)}}
	w := chimw.NewWrapResponseWriter(failedFlush{httptest.NewRecorder()}, 1)
	sse().Handle(w, deliveryRequest(t, http.MethodGet, "", p))
	if got := a.acked(); got != "[]" {
		t.Errorf("SSE acknowledged %s on wrapped flush failure", got)
	}
}
