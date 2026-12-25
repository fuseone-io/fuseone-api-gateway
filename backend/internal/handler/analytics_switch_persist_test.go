// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fuseone/api-gateway/internal/repository"
)

func promUp() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
}

// A switch whose connection fails leaves the stored settings as they were.
func TestAFailedSwitchKeepsTheStoredSettings(t *testing.T) {
	ctx := context.Background()
	h, repo, r, _ := credentialsHandler(t)
	up := promUp()
	defer up.Close()
	w := credentialsRequest(t, r, "POST", "/settings/metrics-backend/switch",
		BackendConfig{Type: "prometheus", Prometheus: &PrometheusSettingsPayload{URL: up.URL}})
	if w.Code != 200 {
		t.Fatalf("first switch: %d %s", w.Code, w.Body)
	}
	before, _ := repo.Get(ctx, "analytics_backend")
	down := promUp()
	down.Close()
	w = credentialsRequest(t, r, "POST", "/settings/metrics-backend/switch",
		BackendConfig{Type: "prometheus", Prometheus: &PrometheusSettingsPayload{URL: down.URL}})
	if w.Code == 200 {
		t.Fatal("a switch to an unreachable backend succeeded")
	}
	after, _ := repo.Get(ctx, "analytics_backend")
	if !bytes.Equal(before, after) {
		t.Errorf("stored settings changed by a failed switch:\n%s\n%s", before, after)
	}
	if h.proxy.CurrentMetricsType() != repository.BackendPrometheus {
		t.Errorf("metrics backend %s after a failed switch", h.proxy.CurrentMetricsType())
	}
}

// The first switch failing leaves no setting behind.
func TestAFailedFirstSwitchStoresNothing(t *testing.T) {
	_, repo, r, _ := credentialsHandler(t)
	down := promUp()
	down.Close()
	w := credentialsRequest(t, r, "POST", "/settings/metrics-backend/switch",
		BackendConfig{Type: "prometheus", Prometheus: &PrometheusSettingsPayload{URL: down.URL}})
	if w.Code == 200 {
		t.Fatal("a switch to an unreachable backend succeeded")
	}
	if raw, _ := repo.Get(context.Background(), "analytics_backend"); raw != nil {
		t.Errorf("stored after a failed first switch: %s", raw)
	}
}

// Settings that cannot be read are not overwritten.
func TestUnreadableSettingsAreNotOverwritten(t *testing.T) {
	ctx := context.Background()
	h, repo, r, user := credentialsHandler(t)
	if err := repo.Upsert(ctx, "analytics_backend", json.RawMessage(`"not an object"`), user); err != nil {
		t.Fatal(err)
	}
	up := promUp()
	defer up.Close()
	w := credentialsRequest(t, r, "POST", "/settings/metrics-backend/switch",
		BackendConfig{Type: "prometheus", Prometheus: &PrometheusSettingsPayload{URL: up.URL}})
	if w.Code == 200 {
		t.Error("switched over settings it could not read")
	}
	if raw, _ := repo.Get(ctx, "analytics_backend"); string(raw) != `"not an object"` {
		t.Errorf("settings overwritten: %s", raw)
	}
	if h.proxy.CurrentMetricsType() != repository.BackendPostgreSQL {
		t.Errorf("metrics backend %s", h.proxy.CurrentMetricsType())
	}
}

// A user with no password, saved or given, is told to give one.
func TestAMissingPasswordIsSaid(t *testing.T) {
	_, _, r, _ := credentialsHandler(t)
	locked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer locked.Close()
	p := PrometheusSettingsPayload{URL: locked.URL, Username: "demo"}
	w := credentialsRequest(t, r, "POST", "/settings/prometheus/test", p)
	if !strings.Contains(w.Body.String(), "no saved password") {
		t.Errorf("test: %s", w.Body)
	}
	w = credentialsRequest(t, r, "POST", "/settings/metrics-backend/switch", BackendConfig{Type: "prometheus", Prometheus: &p})
	if w.Code == 200 || !strings.Contains(w.Body.String(), "no saved password") {
		t.Errorf("switch: %d %s", w.Code, w.Body)
	}
}

// Trace and metrics saved on the same connection with different
// passwords: a switch keeps the password of the slot it edits.
func TestTheEditedSlotsPasswordIsPreferred(t *testing.T) {
	h, _, r, _ := credentialsHandler(t)
	r.POST("/settings/trace-backend/switch", h.SwitchTraceBackend)
	var used atomic.Value
	es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		w.Header().Set("Content-Type", "application/json")
		_, p, _ := req.BasicAuth()
		if p != "trace-only" && p != "metrics-only" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		used.Store(p)
		w.Write([]byte(`{"acknowledged":true}`))
	}))
	defer es.Close()
	with := func(password string) BackendConfig {
		return BackendConfig{Type: "elasticsearch", Elasticsearch: &ESSettingsPayload{Addresses: []string{es.URL}, Username: "demo", Password: password}}
	}
	for _, step := range []struct{ path, password, want string }{
		{"/settings/trace-backend/switch", "trace-only", "trace-only"},
		{"/settings/metrics-backend/switch", "metrics-only", "metrics-only"},
		{"/settings/metrics-backend/switch", "", "metrics-only"},
		{"/settings/trace-backend/switch", "", "trace-only"},
	} {
		used.Store("")
		if w := credentialsRequest(t, r, "POST", step.path, with(step.password)); w.Code != 200 {
			t.Fatalf("%s: %d %s", step.path, w.Code, w.Body)
		}
		if got := used.Load(); got != step.want {
			t.Errorf("%s with password %q connected with %q, want %q", step.path, step.password, got, step.want)
		}
	}
}
