// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	collectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/service"
)

type ingestionSetting struct{ enabled bool }

func (s *ingestionSetting) Get(context.Context, string) (json.RawMessage, error) {
	return json.RawMessage(fmt.Sprintf(`{"enabled":%t,"sample_rate":1}`, s.enabled)), nil
}

// Keep the same collector through settings changes. The buffer has room
// for every request, so a full buffer cannot mask an accepted trace.
func TestTraceIngestionFollowsTracingSetting(t *testing.T) {
	span := &tracepb.Span{
		TraceId: bytes.Repeat([]byte{1}, 16),
		SpanId:  bytes.Repeat([]byte{2}, 8),
		Name:    "request", StartTimeUnixNano: 1, EndTimeUnixNano: 2,
	}
	data, err := proto.Marshal(&collectorpb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{span}}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.TracingConfig{Enabled: true, SampleRate: 1, BufferSize: 16}
	log := zap.NewNop()
	sp := service.NewSystemPolicies(nil, cfg, log)
	store := &ingestionSetting{}
	sp.SetTracingStore(store)
	collector := service.NewTraceCollector(cfg, nil, log)
	collector.Follow(sp.Current)
	h := NewTraceHandler(nil, collector, cfg, sp, nil, nil, log)
	r := gin.New()
	r.POST("/v1/traces", h.ReceiveTraces)
	r.POST("/internal/traces", h.ReceiveTraces)
	for _, enabled := range []bool{false, true, false, true} {
		store.enabled = enabled
		sp.Reload(context.Background())
		want := 0
		if enabled {
			want = 1
		}
		for _, tc := range []struct {
			path, format string
			body         []byte
		}{
			{"/v1/traces", "application/x-protobuf", data},
			{"/internal/traces", "application/json", []byte(`{"trace_id":"example","spans":[]}`)},
		} {
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.format)
			out := httptest.NewRecorder()
			r.ServeHTTP(out, req)
			var reply struct {
				Data struct {
					Accepted *int `json:"accepted"`
				} `json:"data"`
			}
			if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &reply) != nil || reply.Data.Accepted == nil || *reply.Data.Accepted != want {
				t.Errorf("%s, enabled=%t: want %d accepted, got HTTP %d %s", tc.path, enabled, want, out.Code, out.Body.String())
			}
		}
	}
}
