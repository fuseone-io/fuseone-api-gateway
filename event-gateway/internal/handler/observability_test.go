// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"nhooyr.io/websocket"

	"github.com/fuseone/event-gateway/internal/metrics"
	egmw "github.com/fuseone/event-gateway/internal/middleware"
	"github.com/fuseone/event-gateway/internal/stream"
)

var errBroker = errors.New("broker unreachable")

// brokerDown fails every operation.
type brokerDown struct{ stream.StreamProvider }

func (brokerDown) Publish(context.Context, string, stream.PublishRequest) (*stream.PublishResponse, error) {
	return nil, errBroker
}

func (brokerDown) FetchOnce(context.Context, string, string, string, int, time.Duration) (*stream.Batch, error) {
	return nil, errBroker
}

func (brokerDown) Subscribe(context.Context, string, string, string) (<-chan stream.Message, io.Closer, error) {
	return nil, nil, errBroker
}

func (brokerDown) SubscribeSession(context.Context, string, string, string) (<-chan stream.Message, io.Closer, error) {
	return nil, nil, errBroker
}

// observedRequest is a request for the Event API "orders" on a Kafka
// connection, inside a recorded server span.
func observedRequest(t *testing.T, method, body string, p stream.StreamProvider, tp trace.TracerProvider) (*http.Request, trace.Span) {
	t.Helper()
	r := deliveryRequest(t, method, body, p)
	api := egmw.EventAPIFromContext(r.Context())
	api.Slug, api.TopicName, api.Connection.ConnectionType = "orders", "orders.v1", "kafka"
	api.RestProduce, api.WebsocketEnabled = true, true
	ctx, span := tp.Tracer("test").Start(r.Context(), "server", trace.WithSpanKind(trace.SpanKindServer))
	return r.WithContext(ctx), span
}

func spanAttrs(s sdktrace.ReadOnlySpan) map[attribute.Key]attribute.Value {
	out := map[attribute.Key]attribute.Value{}
	for _, kv := range s.Attributes() {
		out[kv.Key] = kv.Value
	}
	return out
}

func recorder(t *testing.T) (*tracetest.SpanRecorder, *sdktrace.TracerProvider) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	return rec, tp
}

// A produce request's call to the broker is a producer span under the
// request's span.
func TestProduceSpan(t *testing.T) {
	spans, tp := recorder(t)
	for _, p := range []stream.StreamProvider{&contractProvider{}, brokerDown{}} {
		r, server := observedRequest(t, http.MethodPost, `{"value":{"a":1}}`, p, tp)
		NewProduceHandler(metrics.NewCollector(), nil, 1<<20).Handle(httptest.NewRecorder(), r)
		server.End()
	}
	ended := spans.Ended()
	if len(ended) != 4 {
		t.Fatalf("%d spans, want 4", len(ended))
	}
	send := ended[0]
	if send.Name() != "send orders.v1" || send.SpanKind() != trace.SpanKindProducer {
		t.Fatalf("span %q kind %v", send.Name(), send.SpanKind())
	}
	if send.Parent().SpanID() != ended[1].SpanContext().SpanID() {
		t.Fatal("the producer span is not under the request's")
	}
	a := spanAttrs(send)
	if a["messaging.system"].AsString() != "kafka" || a["messaging.destination.name"].AsString() != "orders.v1" ||
		a["messaging.operation.type"].AsString() != "send" || a["fuseone.event_api"].AsString() != "orders" {
		t.Fatalf("attributes %v", a)
	}
	if failed := ended[2]; failed.Status().Code != codes.Error || len(failed.Events()) == 0 {
		t.Fatalf("a failed send: status %v, events %v", failed.Status(), failed.Events())
	}
}

func TestConsumeSpan(t *testing.T) {
	spans, tp := recorder(t)
	p := &deliveryProvider{acks: &acks{}}
	p.msgs = []stream.Message{p.acks.msg(1), p.acks.msg(2)}
	r, server := observedRequest(t, http.MethodPost, `{"group_id":"g"}`, p, tp)
	NewConsumeHandler(metrics.NewCollector(), 100, zap.NewNop()).Handle(httptest.NewRecorder(), r)
	server.End()
	receive := spans.Ended()[0]
	a := spanAttrs(receive)
	if receive.Name() != "receive orders.v1" || receive.SpanKind() != trace.SpanKindClient ||
		a["messaging.operation.type"].AsString() != "receive" || a["messaging.batch.message_count"].AsInt64() != 2 {
		t.Fatalf("span %q kind %v attributes %v", receive.Name(), receive.SpanKind(), a)
	}
}

// A failed write or flush returns no batch. A redelivery that succeeds
// should appear just once in both Prometheus and the console.
func TestConsumeCountsOnlyFlushedResponses(t *testing.T) {
	for _, tc := range []struct {
		name string
		w    http.ResponseWriter
	}{
		{"write", &failingWriter{}},
		{"flush", failedFlush{httptest.NewRecorder()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := metrics.NewCollector()
			log := zap.NewNop()
			_, tp := recorder(t)
			h := egmw.Observe(log, tp.Tracer("test"), true)(http.HandlerFunc(NewConsumeHandler(c, 100, log).Handle))
			a := &acks{}
			p := &deliveryProvider{acks: a, msgs: []stream.Message{a.msg(1), a.msg(2)}}
			r := deliveryRequest(t, http.MethodPost, `{"group_id":"g"}`, p)
			id := egmw.EventAPIFromContext(r.Context()).ID
			ctr := c.For(id)
			h.ServeHTTP(tc.w, r)
			if a.committed || !a.closed || ctr.ConsumeTotal.Load() != 0 || ctr.ConsumeMessages.Load() != 0 {
				t.Errorf("failed response: committed=%v closed=%v requests=%d messages=%d",
					a.committed, a.closed, ctr.ConsumeTotal.Load(), ctr.ConsumeMessages.Load())
			}

			p.acks = &acks{}
			r = deliveryRequest(t, http.MethodPost, `{"group_id":"g"}`, p)
			egmw.EventAPIFromContext(r.Context()).ID = id
			h.ServeHTTP(httptest.NewRecorder(), r)
			if !p.acks.committed || ctr.ConsumeTotal.Load() != 1 || ctr.ConsumeMessages.Load() != 2 {
				t.Errorf("after redelivery: committed=%v requests=%d messages=%d",
					p.acks.committed, ctr.ConsumeTotal.Load(), ctr.ConsumeMessages.Load())
			}
		})
	}
}

// The broker's failures are counted by operation, in every protocol.
func TestBrokerErrorsAreCounted(t *testing.T) {
	c := metrics.NewCollector()
	_, tp := recorder(t)

	r, _ := observedRequest(t, http.MethodPost, `{"value":1}`, brokerDown{}, tp)
	id := egmw.EventAPIFromContext(r.Context()).ID
	rec := httptest.NewRecorder()
	NewProduceHandler(c, nil, 1<<20).Handle(rec, r)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("produce %d", rec.Code)
	}

	r, _ = observedRequest(t, http.MethodPost, `{"group_id":"g"}`, brokerDown{}, tp)
	rec = httptest.NewRecorder()
	egmw.EventAPIFromContext(r.Context()).ID = id
	NewConsumeHandler(c, 100, zap.NewNop()).Handle(rec, r)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("consume %d", rec.Code)
	}

	r, _ = observedRequest(t, http.MethodGet, "", brokerDown{}, tp)
	rec = httptest.NewRecorder()
	egmw.EventAPIFromContext(r.Context()).ID = id
	NewStreamHandler(60000, c, zap.NewNop()).Handle(rec, r)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("stream %d", rec.Code)
	}

	ctr := c.For(id)
	if ctr.ProduceTotal.Load() != 1 || ctr.ProduceErrors.Load() != 1 || ctr.PublishErrors.Load() != 1 {
		t.Errorf("produce: total %d errors %d publish errors %d", ctr.ProduceTotal.Load(), ctr.ProduceErrors.Load(), ctr.PublishErrors.Load())
	}
	if ctr.FetchErrors.Load() != 1 || ctr.ConsumeTotal.Load() != 0 {
		t.Errorf("consume: fetch errors %d total %d", ctr.FetchErrors.Load(), ctr.ConsumeTotal.Load())
	}
	if ctr.SubscribeErrors.Load() != 1 || ctr.SSESessions.Load() != 0 {
		t.Errorf("stream: subscribe errors %d sessions %d", ctr.SubscribeErrors.Load(), ctr.SSESessions.Load())
	}
}

func TestSessionsAreCounted(t *testing.T) {
	c := metrics.NewCollector()
	p := &deliveryProvider{acks: &acks{}}
	p.msgs = []stream.Message{p.acks.msg(1)}
	r := deliveryRequest(t, http.MethodGet, "", p)
	id := egmw.EventAPIFromContext(r.Context()).ID
	NewStreamHandler(60000, c, zap.NewNop()).Handle(httptest.NewRecorder(), r)
	ctr := c.For(id)
	if ctr.SSESessions.Load() != 1 || ctr.SSEActive.Load() != 0 || ctr.SSEMessagesSent.Load() != 1 {
		t.Fatalf("sse: sessions %d active %d messages %d", ctr.SSESessions.Load(), ctr.SSEActive.Load(), ctr.SSEMessagesSent.Load())
	}
}

// The first flush commits a 200 on the transport. The wrapper must
// already know it when it sees the first event.
func TestObservedSSEWritesHeadersOnce(t *testing.T) {
	a := &acks{}
	p := &deliveryProvider{acks: a, msgs: []stream.Message{a.msg(1)}}
	api := egmw.EventAPIFromContext(deliveryRequest(t, http.MethodGet, "", p).Context())
	_, tp := recorder(t)
	h := egmw.Observe(zap.NewNop(), tp.Tracer("test"), true)(http.HandlerFunc(sse().Handle))
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), egmw.CtxKeyEventAPI, api)))
	}))
	var warnings bytes.Buffer
	srv.Config.ErrorLog = log.New(&warnings, "", 0)
	srv.Start()
	t.Cleanup(srv.Close)
	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	srv.Close()
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("event: message")) || a.acked() != "[1]" {
		t.Fatalf("status %d, body %q, ack %s, error %v", resp.StatusCode, body, a.acked(), err)
	}
	if warnings.Len() != 0 {
		t.Fatal(warnings.String())
	}
}

// A WebSocket publish the broker refuses is a publish error; a session
// that cannot subscribe, a subscribe error.
func TestWebSocketCountsBrokerErrors(t *testing.T) {
	c := metrics.NewCollector()
	var current stream.StreamProvider
	r := deliveryRequest(t, http.MethodGet, "", nil)
	api := egmw.EventAPIFromContext(r.Context())
	api.Slug, api.WebsocketEnabled, api.WebsocketPublish = "orders", true, true
	h := NewWebSocketHandler(oneAPI{api}, c, allowAll{}, nil, 1<<20, zap.NewNop())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		api.Provider = current
		h.Handle(w, req.WithContext(context.WithValue(req.Context(), egmw.CtxKeyEventAPI, api)))
	}))
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	current = brokerDown{}
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			break
		}
	}
	conn.CloseNow()

	current = &publishDown{}
	conn, _, err = websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"action":"publish","value":1}`)); err != nil {
		t.Fatal(err)
	}
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "publish failed") {
			break
		}
	}
	conn.Close(websocket.StatusNormalClosure, "")

	ctr := c.For(api.ID)
	if ctr.SubscribeErrors.Load() != 1 || ctr.PublishErrors.Load() != 1 || ctr.WSSessions.Load() != 1 {
		t.Fatalf("subscribe errors %d publish errors %d sessions %d", ctr.SubscribeErrors.Load(), ctr.PublishErrors.Load(), ctr.WSSessions.Load())
	}
}

// publishDown streams nothing and refuses every publish.
type publishDown struct{ publishOnly }

func (publishDown) Publish(context.Context, string, stream.PublishRequest) (*stream.PublishResponse, error) {
	return nil, errBroker
}
