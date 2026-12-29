// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"go.opentelemetry.io/otel/trace/noop"

	egmw "github.com/fuseone/event-gateway/internal/middleware"
)

func TestAccessLogBurst(t *testing.T) {
	cfg := accessLogConfig()
	path := filepath.Join(t.TempDir(), "access.log")
	cfg.OutputPaths = []string{path}
	logger, err := cfg.Build()
	if err != nil {
		t.Fatal(err)
	}
	r := newHTTPRouter()
	r.Use(egmw.RequestID)
	r.Use(egmw.Observe(logger, noop.NewTracerProvider().Tracer(""), true))
	r.Get("/ok", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	const requests = 500
	for range requests {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ok", nil))
	}
	if err := logger.Sync(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := bytes.Count(data, []byte(`"msg":"request"`)); got != requests {
		t.Fatalf("logged %d of %d requests", got, requests)
	}
}
