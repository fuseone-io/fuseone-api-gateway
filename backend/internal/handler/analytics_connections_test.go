// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/fuseone/api-gateway/internal/repository"
)

func TestTestingAndSavingResolveTheSameCredentials(t *testing.T) {
	h, _, r, _ := credentialsHandler(t)
	r.POST("/settings/elasticsearch/test", h.TestElasticsearch)
	r.POST("/settings/trace-backend/switch", h.SwitchTraceBackend)
	const password = "synthetic-test-value"
	es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		w.Header().Set("Content-Type", "application/json")
		u, p, _ := req.BasicAuth()
		if u != "demo" || p != password {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"acknowledged":true}`))
	}))
	defer es.Close()
	cfg := &ESSettingsPayload{Addresses: []string{es.URL}, Username: "demo", Password: password}
	req := BackendConfig{Type: "elasticsearch", Elasticsearch: cfg}
	w := credentialsRequest(t, r, "POST", "/settings/trace-backend/switch", req)
	if w.Code != 200 {
		t.Fatalf("initial trace switch: %d", w.Code)
	}
	cfg.Password = ""
	// The console offers the same saved connection on the Metrics tab.
	w = credentialsRequest(t, r, "POST", "/settings/elasticsearch/test", cfg)
	var result struct {
		Data struct {
			OK bool `json:"ok"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !result.Data.OK {
		t.Fatal("test rejected the same saved connection")
	}
	w = credentialsRequest(t, r, "POST", "/settings/metrics-backend/switch", req)
	if w.Code != 200 {
		t.Errorf("connection test succeeded but switching metrics with those fields returned %d: %s", w.Code, w.Body)
	}
	if h.proxy.CurrentTraceType() != repository.BackendElasticsearch {
		t.Error("unexpected trace change")
	}
}

func TestASealedCredentialWithoutTheKeyIsNotSent(t *testing.T) {
	h, _, r, _ := credentialsHandler(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	defer srv.Close()
	p := &PrometheusSettingsPayload{URL: srv.URL, Username: "demo", Password: "synthetic-only"}
	w := credentialsRequest(t, r, "POST", "/settings/metrics-backend/switch", BackendConfig{Type: "prometheus", Prometheus: p})
	if w.Code != 200 {
		t.Fatalf("initial save: %d", w.Code)
	}
	p.Password = ""
	h.SetSealer(nil)
	calls.Store(0)
	w = credentialsRequest(t, r, "POST", "/settings/prometheus/test", p)
	var result struct {
		Data struct {
			OK bool `json:"ok"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Data.OK {
		t.Error("test reported success without the local key required to read the credential")
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("cannot open saved credential without the key, expected a local error before contacting the server, got %d request(s) and HTTP %d", n, w.Code)
	}
}

func TestElasticsearchAPIKeySurvivesAReload(t *testing.T) {
	h, _, r, _ := credentialsHandler(t)
	r.POST("/settings/elasticsearch/test", h.TestElasticsearch)
	es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		w.Header().Set("Content-Type", "application/json")
		user, password, _ := req.BasicAuth()
		if !(user == "demo" && password == "test-only-password") && req.Header.Get("Authorization") != "APIKey test-only-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"acknowledged":true}`))
	}))
	defer es.Close()
	switchMetrics := func(p *ESSettingsPayload) {
		t.Helper()
		w := credentialsRequest(t, r, "POST", "/settings/metrics-backend/switch", BackendConfig{Type: "elasticsearch", Elasticsearch: p})
		if w.Code != 200 {
			t.Fatalf("switch with provided credentials: %d", w.Code)
		}
	}
	addresses := []string{es.URL}
	switchMetrics(&ESSettingsPayload{Addresses: addresses, Username: "demo", Password: "test-only-password"})
	// The existing username is still visible when an API key is entered.
	switchMetrics(&ESSettingsPayload{Addresses: addresses, Username: "demo", APIKey: "test-only-key"})
	// Reload the non-secret fields, just as the console does.
	w := credentialsRequest(t, r, "GET", "/settings/analytics_backend", nil)
	var view struct {
		Data AnalyticsBackendSettings `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Data.MetricsBackend == nil || view.Data.MetricsBackend.Elasticsearch == nil {
		t.Fatal("expected saved metrics settings")
	}
	loaded := view.Data.MetricsBackend.Elasticsearch
	if loaded.Password != "" || loaded.APIKey != "" {
		t.Fatal("settings included credentials")
	}
	w = credentialsRequest(t, r, "POST", "/settings/elasticsearch/test", loaded)
	var result struct {
		Data struct {
			OK      bool   `json:"ok"`
			Message string `json:"message"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !result.Data.OK {
		t.Errorf("testing immediately after switching from password to API key and reloading failed: %s", result.Data.Message)
	}
}

// A new host or a different user must not inherit a stored password.
func TestAnotherDestinationGetsNoSavedPassword(t *testing.T) {
	_, _, r, _ := credentialsHandler(t)
	var wrongIdentity atomic.Bool
	const pass = "test-only-value"
	var ready atomic.Bool
	serve := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, p, _ := req.BasicAuth()
		if ready.Load() && p != "" {
			wrongIdentity.Store(true)
		}
		w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	})
	original := httptest.NewServer(serve)
	defer original.Close()
	other := httptest.NewServer(serve)
	defer other.Close()
	p := &PrometheusSettingsPayload{URL: original.URL, Username: "demo", Password: pass}
	w := credentialsRequest(t, r, "POST", "/settings/metrics-backend/switch", BackendConfig{Type: "prometheus", Prometheus: p})
	if w.Code != 200 {
		t.Fatalf("initial save: %d", w.Code)
	}
	ready.Store(true)
	for _, next := range []PrometheusSettingsPayload{{URL: original.URL, Username: "other"}, {URL: other.URL, Username: "demo"}} {
		credentialsRequest(t, r, "POST", "/settings/prometheus/test", next)
		if wrongIdentity.Load() {
			t.Error("reused password for a different user or address")
		}
	}
}
