// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

const (
	parentTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	parentSpan  = "00f067aa0ba902b7"
	traceparent = "00-" + parentTrace + "-" + parentSpan + "-01"
)

func TestRequestIDKeepsAValidOne(t *testing.T) {
	var seen string
	h := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = RequestIDFrom(r.Context())
	}))
	for _, id := range []string{"abc-123", "gw:7f/3+x=", strings.Repeat("a", 128)} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Request-ID", id)
		h.ServeHTTP(rec, req)
		if seen != id || rec.Header().Get("X-Request-ID") != id {
			t.Errorf("%q: handler saw %q, answered %q", id, seen, rec.Header().Get("X-Request-ID"))
		}
	}
}

// An id that is too long or carries spaces or control characters would
// forge log lines and headers: it is replaced.
func TestRequestIDReplacesAnInvalidOne(t *testing.T) {
	var seen string
	h := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = RequestIDFrom(r.Context())
	}))
	for _, id := range []string{"", strings.Repeat("a", 129), "a b", "a\tb", "é", "a\x7fb"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header["X-Request-Id"] = []string{id}
		h.ServeHTTP(rec, req)
		if _, err := uuid.Parse(seen); err != nil || seen == id {
			t.Errorf("%q: handler saw %q", id, seen)
		}
		if rec.Header().Get("X-Request-ID") != seen {
			t.Errorf("%q: answered %q, handler saw %q", id, rec.Header().Get("X-Request-ID"), seen)
		}
	}
}

// observed serves a chi router behind RequestID and Observe.
func observed(t *testing.T, tracer trace.Tracer, access bool) (http.Handler, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	r := chi.NewRouter()
	r.Use(RequestID)
	r.Use(Observe(zap.New(core), tracer, access))
	r.Get("/health", func(w http.ResponseWriter, r *http.Request) {})
	r.Route("/topics/{topic}", func(r chi.Router) {
		r.Post("/produce", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"data":{}}`))
		})
		r.Post("/consume", func(w http.ResponseWriter, r *http.Request) {
			WriteError(w, http.StatusBadGateway, "consume failed")
		})
	})
	return r, logs
}

func fields(e observer.LoggedEntry) map[string]any {
	return e.ContextMap()
}

func TestAccessLog(t *testing.T) {
	h, logs := observed(t, noop.NewTracerProvider().Tracer(""), true)
	req := httptest.NewRequest(http.MethodPost, "/topics/orders/produce?access_token=secret", nil)
	req.Header.Set("X-Request-ID", "req-1")
	req.RemoteAddr = "10.0.0.7:5100"
	h.ServeHTTP(httptest.NewRecorder(), req)

	entries := logs.FilterMessage("request").All()
	if len(entries) != 1 {
		t.Fatalf("%d access lines, want 1: %v", len(entries), logs.All())
	}
	f := fields(entries[0])
	for k, want := range map[string]any{
		"request_id": "req-1",
		"method":     "POST",
		"route":      "/topics/{topic}/produce",
		"path":       "/topics/orders/produce",
		"status":     int64(201),
		"bytes":      int64(11),
		"remote_ip":  "10.0.0.7",
	} {
		if f[k] != want {
			t.Errorf("%s = %#v, want %#v", k, f[k], want)
		}
	}
	if _, ok := f["duration"]; !ok {
		t.Error("no duration")
	}
	if _, ok := f["trace_id"]; ok {
		t.Error("a trace_id without a trace")
	}
	for _, e := range logs.All() {
		for _, v := range fields(e) {
			if s, ok := v.(string); ok && strings.Contains(s, "secret") {
				t.Fatalf("the query string was logged: %v", fields(e))
			}
		}
	}
	if entries[0].Level != zapcore.InfoLevel {
		t.Errorf("level %v", entries[0].Level)
	}

	// A broker failure is a warning.
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/topics/orders/consume", nil))
	last := logs.FilterMessage("request").All()
	if e := last[len(last)-1]; e.Level != zapcore.WarnLevel || fields(e)["status"] != int64(502) {
		t.Errorf("5xx line: %v %v", e.Level, fields(e))
	}
}

func TestAccessLogSkipsProbesAndCanBeOff(t *testing.T) {
	h, logs := observed(t, noop.NewTracerProvider().Tracer(""), true)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/health", nil))
	if n := logs.Len(); n != 0 {
		t.Fatalf("a probe logged %d lines", n)
	}
	h, logs = observed(t, noop.NewTracerProvider().Tracer(""), false)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/topics/orders/produce", nil))
	if n := logs.Len(); n != 0 {
		t.Fatalf("access logs off logged %d lines", n)
	}
}

// Without an exporter the trace id fuseone-gw sent still reaches the log,
// so its line and the gateway's match.
func TestAccessLogCarriesTheTraceWithoutTracing(t *testing.T) {
	h, logs := observed(t, noop.NewTracerProvider().Tracer(""), true)
	req := httptest.NewRequest(http.MethodPost, "/topics/orders/produce", nil)
	req.Header.Set("traceparent", traceparent)
	h.ServeHTTP(httptest.NewRecorder(), req)
	line := fields(logs.FilterMessage("request").All()[0])
	if line["trace_id"] != parentTrace {
		t.Fatalf("trace_id %v, want %s", line["trace_id"], parentTrace)
	}
	if _, ok := line["span_id"]; ok {
		t.Fatalf("span_id %v: the gateway's span, not this request's", line["span_id"])
	}
}

func attrs(s sdktrace.ReadOnlySpan) map[attribute.Key]attribute.Value {
	out := map[attribute.Key]attribute.Value{}
	for _, kv := range s.Attributes() {
		out[kv.Key] = kv.Value
	}
	return out
}

// The server span continues fuseone-gw's trace and is named by the route.
func TestServerSpanContinuesTheTrace(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	h, logs := observed(t, tp.Tracer("test"), true)

	req := httptest.NewRequest(http.MethodPost, "/topics/orders/produce", nil)
	req.Header.Set("traceparent", traceparent)
	h.ServeHTTP(httptest.NewRecorder(), req)
	req = httptest.NewRequest(http.MethodPost, "/topics/orders/consume", nil)
	req.Header.Set("traceparent", traceparent)
	h.ServeHTTP(httptest.NewRecorder(), req)

	spans := rec.Ended()
	if len(spans) != 2 {
		t.Fatalf("%d spans, want 2", len(spans))
	}
	s := spans[0]
	if s.Name() != "POST /topics/{topic}/produce" || s.SpanKind() != trace.SpanKindServer {
		t.Fatalf("span %q kind %v", s.Name(), s.SpanKind())
	}
	if s.SpanContext().TraceID().String() != parentTrace || s.Parent().SpanID().String() != parentSpan || !s.Parent().IsRemote() {
		t.Fatalf("span trace %s parent %s", s.SpanContext().TraceID(), s.Parent().SpanID())
	}
	a := attrs(s)
	if a["http.request.method"].AsString() != "POST" || a["http.route"].AsString() != "/topics/{topic}/produce" ||
		a["url.path"].AsString() != "/topics/orders/produce" || a["http.response.status_code"].AsInt64() != 201 {
		t.Fatalf("attributes %v", a)
	}
	if s.Status().Code != codes.Unset {
		t.Fatalf("2xx status %v", s.Status())
	}
	if spans[1].Status().Code != codes.Error {
		t.Fatalf("5xx status %v", spans[1].Status())
	}
	line := fields(logs.FilterMessage("request").All()[0])
	if line["trace_id"] != parentTrace || line["span_id"] != s.SpanContext().SpanID().String() {
		t.Fatalf("log trace %v span %v, span %s", line["trace_id"], line["span_id"], s.SpanContext().SpanID())
	}
}

// SSE needs Flush and the WebSocket upgrade Hijack, through the wrapper.
// An upgraded connection logs 101.
func TestObserveKeepsFlushAndHijack(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	var flush, hijack bool
	h := Observe(zap.New(core), noop.NewTracerProvider().Tracer(""), true)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, flush = w.(http.Flusher)
		hj, ok := w.(http.Hijacker)
		hijack = ok
		if !ok {
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("GET /topics/orders/ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !flush || !hijack {
		t.Fatalf("flusher %v hijacker %v", flush, hijack)
	}
	srv.Close()
	entries := logs.FilterMessage("request").All()
	if len(entries) != 1 || fields(entries[0])["status"] != int64(101) {
		t.Fatalf("upgrade line %v", logs.All())
	}
}

// The probes are neither logged nor traced.
func TestProbesAreNotTraced(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	h, logs := observed(t, tp.Tracer("test"), true)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/health", nil))
	if n := len(rec.Ended()); n != 0 || logs.Len() != 0 {
		t.Fatalf("a probe made %d spans and %d lines", n, logs.Len())
	}
}

func TestOnlyProbeRoutesSkipObservation(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	h, logs := observed(t, tp.Tracer("test"), true)
	for _, target := range []string{"/health", "/health/live"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, target, nil))
	}
	if len(rec.Ended()) != 0 || logs.Len() != 0 {
		t.Fatal("observed a probe")
	}
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/healthy", nil),
		httptest.NewRequest(http.MethodGet, "/health/missing", nil),
		httptest.NewRequest(http.MethodPost, "/health", nil),
	} {
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	if len(rec.Ended()) != 3 || logs.Len() != 3 {
		t.Fatalf("non-probes: %d spans, %d access lines, want 3 each", len(rec.Ended()), logs.Len())
	}
}
