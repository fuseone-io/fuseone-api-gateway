// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func clearEnv(t *testing.T) {
	for _, k := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_SDK_DISABLED", "OTEL_SERVICE_NAME", "OTEL_TRACES_SAMPLER", "OTEL_RESOURCE_ATTRIBUTES"} {
		t.Setenv(k, "")
	}
}

// Without an OTLP endpoint nothing is recorded or sent.
func TestTracingOffWithoutAnEndpoint(t *testing.T) {
	clearEnv(t)
	tp, shutdown, err := Setup(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(context.Background())
	if _, ok := tp.(*sdktrace.TracerProvider); ok {
		t.Fatal("an SDK provider without an endpoint")
	}
	_, span := tp.Tracer("t").Start(context.Background(), "x")
	if span.IsRecording() {
		t.Fatal("a span is recorded without an endpoint")
	}
}

func TestTracingOffWhenDisabled(t *testing.T) {
	clearEnv(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_SDK_DISABLED", "true")
	tp, shutdown, err := Setup(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(context.Background())
	if _, ok := tp.(*sdktrace.TracerProvider); ok {
		t.Fatal("OTEL_SDK_DISABLED=true left tracing on")
	}
}

// With an endpoint the spans go over OTLP/HTTP, named after the service.
func TestTracingExportsOverOTLP(t *testing.T) {
	for _, tc := range []struct{ name, env, want string }{
		{"default", "", "fuseone-event-gateway"},
		{"OTEL_SERVICE_NAME", "events-eu", "events-eu"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			var mu sync.Mutex
			var got []*collectortrace.ExportTraceServiceRequest
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if r.URL.Path != "/v1/traces" || r.Header.Get("Content-Type") != "application/x-protobuf" {
					t.Errorf("%s %s %s", r.Method, r.URL.Path, r.Header.Get("Content-Type"))
				}
				var req collectortrace.ExportTraceServiceRequest
				if err := proto.Unmarshal(body, &req); err != nil {
					t.Error(err)
				}
				mu.Lock()
				got = append(got, &req)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/x-protobuf")
			}))
			defer srv.Close()
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
			if tc.env != "" {
				t.Setenv("OTEL_SERVICE_NAME", tc.env)
			}

			tp, shutdown, err := Setup(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			_, span := tp.Tracer("t").Start(context.Background(), "POST /topics/{topic}/produce")
			span.End()
			if err := shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(got) == 0 || len(got[0].ResourceSpans) == 0 {
				t.Fatal("no spans exported")
			}
			rs := got[0].ResourceSpans[0]
			service := ""
			for _, kv := range rs.GetResource().GetAttributes() {
				if kv.GetKey() == "service.name" {
					service = kv.GetValue().GetStringValue()
				}
			}
			if service != tc.want {
				t.Fatalf("service.name %q, want %q", service, tc.want)
			}
			if name := rs.ScopeSpans[0].Spans[0].GetName(); name != "POST /topics/{topic}/produce" {
				t.Fatalf("span %q", name)
			}
		})
	}
}
