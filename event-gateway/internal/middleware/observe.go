// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// traceContext reads the W3C traceparent fuseone-gw sends.
var traceContext = propagation.TraceContext{}

// Observe continues the trace of the request's traceparent with a server
// span, and, with access on, logs a line per request once it ends. The
// probes (/health) are neither traced nor logged. The line carries the request id (set
// RequestID first), the route, the path without its query, the status, the
// bytes written, the duration and the trace. An upgraded connection
// (WebSocket) logs 101 and the session's duration.
func Observe(logger *zap.Logger, tracer trace.Tracer, access bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && (r.URL.Path == "/health" || r.URL.Path == "/health/live") {
				next.ServeHTTP(w, r)
				return
			}
			start := time.Now()
			ctx := traceContext.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
			ctx, span := tracer.Start(ctx, r.Method, trace.WithSpanKind(trace.SpanKindServer),
				trace.WithAttributes(
					attribute.String("http.request.method", r.Method),
					attribute.String("url.path", r.URL.Path),
				))
			ww := chimw.NewWrapResponseWriter(w, r.ProtoMajor)

			defer func() {
				status := ww.Status()
				if status == 0 {
					status = http.StatusOK
					if upgraded(r) {
						status = http.StatusSwitchingProtocols
					}
				}
				route := ""
				if rc := chi.RouteContext(r.Context()); rc != nil {
					route = rc.RoutePattern()
				}
				if route != "" {
					span.SetName(r.Method + " " + route)
					span.SetAttributes(attribute.String("http.route", route))
				}
				span.SetAttributes(attribute.Int("http.response.status_code", status))
				if status >= 500 {
					span.SetStatus(codes.Error, http.StatusText(status))
				}
				recording := span.IsRecording()
				span.End()

				if !access {
					return
				}
				level := zapcore.InfoLevel
				if status >= 500 {
					level = zapcore.WarnLevel
				}
				if ce := logger.Check(level, "request"); ce != nil {
					fields := []zap.Field{
						zap.String("request_id", RequestIDFrom(r.Context())),
						zap.String("method", r.Method),
						zap.String("route", route),
						zap.String("path", r.URL.Path),
						zap.Int("status", status),
						zap.Int("bytes", ww.BytesWritten()),
						zap.Duration("duration", time.Since(start)),
						zap.String("remote_ip", remoteIP(r.RemoteAddr)),
					}
					// Without tracing the span is the gateway's: only its
					// trace is this request's.
					if sc := span.SpanContext(); sc.IsValid() {
						fields = append(fields, zap.String("trace_id", sc.TraceID().String()))
						if recording {
							fields = append(fields, zap.String("span_id", sc.SpanID().String()))
						}
					}
					ce.Write(fields...)
				}
			}()

			next.ServeHTTP(ww, r.WithContext(ctx))
		})
	}
}

// upgraded tells a WebSocket upgrade, whose 101 goes through the hijacked
// connection and not through WriteHeader.
func upgraded(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

func remoteIP(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}
