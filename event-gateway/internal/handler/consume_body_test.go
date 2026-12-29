// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fuseone/event-gateway/internal/metrics"
	"go.uber.org/zap"
)

// A malformed or oversized consume request must never advance the group.
func TestConsumeChecksWholeRequestBeforeFetching(t *testing.T) {
	for _, tc := range []struct {
		name, tail string
		status     int
		code       string
	}{
		{"trailing data", "oops", 400, "invalid_request"},
		{"second object", `{"max_messages":1}`, 400, "invalid_request"},
		{"over limit", strings.Repeat(" ", maxConsumeBody), 413, "payload_too_large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &contractProvider{deliveryProvider: deliveryProvider{acks: &acks{}, msgs: mixed()}}
			rec := httptest.NewRecorder()
			NewConsumeHandler(metrics.NewCollector(), 1000, zap.NewNop()).Handle(rec, deliveryRequest(t, http.MethodPost, `{"group_id":"g"}`+tc.tail, p))
			if rec.Code != tc.status || p.asked != 0 || p.acks.committed {
				t.Fatalf("status %d, fetched up to %d, committed %t", rec.Code, p.asked, p.acks.committed)
			}
			if code, _ := errorOf(t, rec); code != tc.code {
				t.Errorf("code = %q", code)
			}
		})
	}
}
