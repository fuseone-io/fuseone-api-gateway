// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// Two separate API keys for the same Elasticsearch cluster. After
// retiring the trace key, both operations on Metrics should still use
// the metrics key. Exercise the current console request format.
func TestTheMetricsTabTestsItsOwnConnection(t *testing.T) {
	h, _, r, _ := credentialsHandler(t)
	r.POST("/settings/elasticsearch/test", h.TestElasticsearch)
	r.POST("/settings/trace-backend/switch", h.SwitchTraceBackend)
	var retired atomic.Bool
	var usedTrace atomic.Bool
	es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		w.Header().Set("Content-Type", "application/json")
		switch req.Header.Get("Authorization") {
		case "APIKey synthetic-trace":
			if retired.Load() {
				usedTrace.Store(true)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		case "APIKey synthetic-metrics":
		default:
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"acknowledged":true}`))
	}))
	defer es.Close()
	switchTo := func(slot, key string) {
		t.Helper()
		cfg := BackendConfig{Type: "elasticsearch", Elasticsearch: &ESSettingsPayload{Addresses: []string{es.URL}, APIKey: key}}
		w := credentialsRequest(t, r, "POST", "/settings/"+slot+"-backend/switch", cfg)
		if w.Code != 200 {
			t.Fatalf("%s switch: %d", slot, w.Code)
		}
	}
	switchTo("trace", "synthetic-trace")
	switchTo("metrics", "synthetic-metrics")
	retired.Store(true)
	// the console says which tab tests the connection
	request := map[string]any{"addresses": []string{es.URL}, "username": "", "password": "", "api_key": "", "slot": "metrics"}
	w := credentialsRequest(t, r, "POST", "/settings/elasticsearch/test", request)
	var resp struct {
		Data struct {
			OK      bool   `json:"ok"`
			Message string `json:"message"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	usedTraceForTest := usedTrace.Swap(false)
	switchTo("metrics", "")
	if usedTrace.Load() {
		t.Error("saving metrics used the trace key")
	}
	if usedTraceForTest || !resp.Data.OK {
		t.Errorf("saving metrics succeeded, but testing used the trace key: %t, test ok: %t (%s)", usedTraceForTest, resp.Data.OK, resp.Data.Message)
	}
}
