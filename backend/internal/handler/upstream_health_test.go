// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// mockApiDefReaderForHealth implements ApiDefReader for upstream health tests.
type mockApiDefReaderForHealth struct {
	result *model.ApiDefinition
	err    error
}

func (m *mockApiDefReaderForHealth) GetByID(_ context.Context, _ uuid.UUID) (*model.ApiDefinition, error) {
	return m.result, m.err
}

func setupHealthTest(controlHandler http.HandlerFunc) (*UpstreamHealthHandler, *httptest.Server) {
	controlServer := httptest.NewServer(controlHandler)

	cfg := &config.APISIXConfig{
		AdminURL:   "http://localhost:9180",
		APIKey:     "test-key",
		ControlURL: controlServer.URL,
	}
	client := fallbackRegistry(cfg)

	handler := NewUpstreamHealthHandler(client, &mockApiDefReaderForHealth{})
	return handler, controlServer
}

func setupHealthTestWithApiDefs(controlHandler http.HandlerFunc, apiDef *model.ApiDefinition) (*UpstreamHealthHandler, *httptest.Server) {
	controlServer := httptest.NewServer(controlHandler)

	cfg := &config.APISIXConfig{
		AdminURL:   "http://localhost:9180",
		APIKey:     "test-key",
		ControlURL: controlServer.URL,
	}
	client := fallbackRegistry(cfg)

	handler := NewUpstreamHealthHandler(client, &mockApiDefReaderForHealth{result: apiDef})
	return handler, controlServer
}

func TestGetHealth_Success(t *testing.T) {
	healthData := `[{"name":"/apisix/upstreams/1","nodes":[{"ip":"127.0.0.1","port":8080,"status":"healthy","counter":{"http_failure":0,"success":10,"timeout_failure":0,"tcp_failure":0}}],"type":"http"}]`

	handler, server := setupHealthTest(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/healthcheck" {
			t.Errorf("expected path /v1/healthcheck, got %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(healthData))
	})
	defer server.Close()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/api/monitoring/upstream-health", nil)

	handler.GetHealth(c)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}

	var resp struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}

	var checkers []map[string]interface{}
	if err := json.Unmarshal(resp.Data, &checkers); err != nil {
		t.Fatalf("failed to parse data: %v", err)
	}

	if len(checkers) != 1 {
		t.Errorf("expected 1 checker, got %d", len(checkers))
	}
}

func TestGetHealth_ControlAPIError(t *testing.T) {
	handler, server := setupHealthTest(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"error": "control API unavailable"}`))
	})
	defer server.Close()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/api/monitoring/upstream-health", nil)

	handler.GetHealth(c)

	if w.Code != http.StatusBadGateway {
		t.Errorf("expected status 502, got %d", w.Code)
	}

	var resp struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Error.Code != "CONTROL_API_ERROR" {
		t.Errorf("expected error code CONTROL_API_ERROR, got %s", resp.Error.Code)
	}
}

func TestGetHealth_EmptyResponse(t *testing.T) {
	handler, server := setupHealthTest(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	})
	defer server.Close()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/api/monitoring/upstream-health", nil)

	handler.GetHealth(c)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}
}

func TestGetHealth_ConnectionRefused(t *testing.T) {
	cfg := &config.APISIXConfig{
		AdminURL:   "http://localhost:9180",
		APIKey:     "test-key",
		ControlURL: "http://localhost:1",
	}
	client := fallbackRegistry(cfg)
	handler := NewUpstreamHealthHandler(client, &mockApiDefReaderForHealth{})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/api/monitoring/upstream-health", nil)

	handler.GetHealth(c)

	if w.Code != http.StatusBadGateway {
		t.Errorf("expected status 502 for connection error, got %d", w.Code)
	}
}

func TestGetHealthForAPI_FiltersByService(t *testing.T) {
	healthData := `[
		{"name":"/apisix/services/svc-123","nodes":[{"ip":"10.0.0.1","port":8080,"status":"healthy","counter":{"http_failure":0,"success":50,"timeout_failure":0,"tcp_failure":0}}],"type":"http"},
		{"name":"/apisix/services/svc-other","nodes":[{"ip":"10.0.0.2","port":8080,"status":"unhealthy","counter":{"http_failure":5,"success":10,"timeout_failure":0,"tcp_failure":0}}],"type":"http"},
		{"name":"/apisix/upstreams/ups-999","nodes":[{"ip":"10.0.0.3","port":9090,"status":"healthy","counter":{"http_failure":0,"success":100,"timeout_failure":0,"tcp_failure":0}}],"type":"http"}
	]`

	svcID := "svc-123"
	apiDef := &model.ApiDefinition{
		ID:              uuid.New(),
		APISIXServiceID: &svcID,
		APISIXRouteIDs:  json.RawMessage(`["route-a"]`),
	}

	handler, server := setupHealthTestWithApiDefs(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(healthData))
	}, apiDef)
	defer server.Close()

	r := gin.New()
	r.GET("/api/apis/:id/health", handler.GetHealthForAPI)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/apis/"+apiDef.ID.String()+"/health", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}

	// Should only return the checker matching svc-123, not svc-other or ups-999
	if len(resp.Data) != 1 {
		t.Errorf("expected 1 filtered checker, got %d", len(resp.Data))
	}
}

func TestGetHealthForAPI_NotDeployed(t *testing.T) {
	// API without APISIX resources
	apiDef := &model.ApiDefinition{
		ID:         uuid.New(),
		SyncStatus: "draft",
	}

	handler, server := setupHealthTestWithApiDefs(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	}, apiDef)
	defer server.Close()

	r := gin.New()
	r.GET("/api/apis/:id/health", handler.GetHealthForAPI)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/apis/"+apiDef.ID.String()+"/health", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp struct {
		Data []interface{} `json:"data"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp)
	if len(resp.Data) != 0 {
		t.Errorf("expected empty data for undeployed API, got %d items", len(resp.Data))
	}
}

func TestGetHealthForAPI_NotFound(t *testing.T) {
	// apiDefs returns nil (not found)
	handler, server := setupHealthTestWithApiDefs(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	}, nil)
	defer server.Close()

	r := gin.New()
	r.GET("/api/apis/:id/health", handler.GetHealthForAPI)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/apis/"+uuid.New().String()+"/health", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
}

// An API's checkers are its service's and routes' (by type and id exactly)
// and those of the upstreams they name; an upstream whose id is a route's
// or service's is another resource.
func TestGetHealthForAPI_MatchesResourcesByTypeAndID(t *testing.T) {
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/services/svc-123"):
			w.Write([]byte(`{"key":"/apisix/services/svc-123","value":{"id":"svc-123","upstream_id":"ups-1"}}`))
		case strings.HasSuffix(r.URL.Path, "/routes/route-a"):
			w.Write([]byte(`{"key":"/apisix/routes/route-a","value":{"id":"route-a","upstream_id":"ups-2"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer admin.Close()
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`[
			{"name":"/apisix/services/svc-123","nodes":[],"type":"http"},
			{"name":"/apisix/routes/route-a","nodes":[],"type":"http"},
			{"name":"/apisix/upstreams/ups-1","nodes":[],"type":"http"},
			{"name":"/apisix/upstreams/ups-2","nodes":[],"type":"http"},
			{"name":"/apisix/upstreams/svc-123","nodes":[],"type":"http"},
			{"name":"/apisix/upstreams/route-a","nodes":[],"type":"http"},
			{"name":"/apisix/routes/route-ab","nodes":[],"type":"http"}
		]`))
	}))
	defer control.Close()
	svcID := "svc-123"
	apiDef := &model.ApiDefinition{ID: uuid.New(), APISIXServiceID: &svcID, APISIXRouteIDs: json.RawMessage(`["route-a"]`)}
	cfg := &config.APISIXConfig{AdminURL: admin.URL, APIKey: "k", ControlURL: control.URL}
	handler := NewUpstreamHealthHandler(fallbackRegistry(cfg), &mockApiDefReaderForHealth{result: apiDef})

	r := gin.New()
	r.GET("/api/apis/:id/health", handler.GetHealthForAPI)
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/apis/"+apiDef.ID.String()+"/health", nil)
	r.ServeHTTP(w, req)
	var resp struct {
		Data []struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range resp.Data {
		names = append(names, c.Name)
	}
	want := "/apisix/services/svc-123,/apisix/routes/route-a,/apisix/upstreams/ups-1,/apisix/upstreams/ups-2"
	if strings.Join(names, ",") != want {
		t.Fatalf("checkers %v, want %s", names, want)
	}
}

// The gateway takes an upstream_id as a string or a number, at the top of
// the object or in the Admin API's value.
func TestUpstreamIDIn_StringOrNumber(t *testing.T) {
	for raw, want := range map[string]string{
		`{"upstream_id":"7"}`:                           "7",
		`{"upstream_id":7}`:                             "7",
		`{"value":{"upstream_id":"7"}}`:                 "7",
		`{"value":{"upstream_id":7}}`:                   "7",
		`{"key":"/apisix/routes/r","value":{"id":"r"}}`: "",
		`{"upstream_id":null}`:                          "",
		`not json`:                                      "",
	} {
		if got := upstreamIDIn([]byte(raw)); got != want {
			t.Errorf("%s: %q, want %q", raw, got, want)
		}
	}
}
