// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"
)

func TestEGMetricsScraperSendsTheToken(t *testing.T) {
	const token = "tttttttttttttttttttttttttttttttt"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/metrics" || r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()

	if err := NewEGMetricsScraper(nil, srv.URL, token, zap.NewNop()).scrape(context.Background()); err != nil {
		t.Fatalf("with the token: %v", err)
	}
	err := NewEGMetricsScraper(nil, srv.URL, "wrong", zap.NewNop()).scrape(context.Background())
	if err == nil || err.Error() != ErrEventGatewayToken {
		t.Fatalf("refused token: %v", err)
	}
}
