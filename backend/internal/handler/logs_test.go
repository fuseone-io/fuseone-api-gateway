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

	"github.com/fuseone/api-gateway/internal/repository"
)

type fakeLogEngines struct {
	rows map[uuid.UUID]repository.LogEngine
}

func (f *fakeLogEngines) Get(_ context.Context, env uuid.UUID) (*repository.LogEngine, error) {
	if e, ok := f.rows[env]; ok {
		return &e, nil
	}
	return nil, nil
}

func (f *fakeLogEngines) Put(_ context.Context, e *repository.LogEngine) error {
	f.rows[e.EnvironmentID] = *e
	return nil
}

// Reversible stand-in for the crypto service.
type fakeSealer struct{}

func (fakeSealer) Encrypt(p []byte) ([]byte, error) { return append([]byte("sealed:"), p...), nil }
func (fakeSealer) Decrypt(p []byte) ([]byte, error) {
	return []byte(strings.TrimPrefix(string(p), "sealed:")), nil
}

// A stand-in for `fuseone-gw logs serve`: it records what it was asked.
type fakeLogsServe struct {
	srv   *httptest.Server
	asked []*http.Request
}

func newFakeLogsServe(t *testing.T) *fakeLogsServe {
	f := &fakeLogsServe{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.asked = append(f.asked, r)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer t0ken" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"missing or wrong bearer token"}`))
			return
		}
		switch r.URL.Path {
		case "/v1/environments":
			_, _ = w.Write([]byte(`{"environments":["prod","stage"]}`))
		case "/v1/logs":
			if r.URL.Query().Get("status") == "bad" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"bad status \"bad\""}`))
				return
			}
			_, _ = w.Write([]byte(`{"records":[{"id":"01X","status":503}],"next_cursor":"1.01X","scanned":{"files":2}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func logsRouter(h *LogsHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/environments/:id/log-engine", h.GetEngine)
	r.PUT("/api/environments/:id/log-engine", h.PutEngine)
	r.POST("/api/environments/:id/log-engine/test", h.TestEngine)
	r.GET("/api/logs", h.Search)
	r.GET("/api/logs/engine", h.CurrentEngine)
	return r
}

func do(r *gin.Engine, method, path, body string) (int, map[string]any) {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func newLogsHandler(env uuid.UUID, store *fakeLogEngines, audit *fakeAuditor) *LogsHandler {
	return NewLogsHandler(store, fakeSealer{},
		func(context.Context, uuid.UUID) (uuid.UUID, error) { return env, nil },
		func(context.Context, uuid.UUID) (string, error) { return "production", nil },
		audit)
}

func TestLogEngineIsSetPerEnvironmentAndItsTokenNeverShown(t *testing.T) {
	env := uuid.New()
	store := &fakeLogEngines{rows: map[uuid.UUID]repository.LogEngine{}}
	audit := &fakeAuditor{}
	r := logsRouter(newLogsHandler(env, store, audit))
	path := "/api/environments/" + env.String() + "/log-engine"

	code, body := do(r, "GET", path, "")
	if code != 200 || body["data"].(map[string]any)["engine"] != "none" {
		t.Fatalf("unset engine: %d %v", code, body)
	}
	code, body = do(r, "PUT", path, `{"engine":"logstore","url":"http://logs:9095/","token":"t0ken","store_environment":"prod"}`)
	if code != 200 {
		t.Fatalf("put: %d %v", code, body)
	}
	saved := store.rows[env]
	if string(saved.Token) != "sealed:t0ken" || saved.URL != "http://logs:9095" {
		t.Fatalf("stored %+v", saved)
	}
	if len(audit.details) != 1 || strings.Contains(audit.details[0], "t0ken") {
		t.Fatalf("audit %v", audit.details)
	}
	code, body = do(r, "GET", path, "")
	data := body["data"].(map[string]any)
	if code != 200 || data["has_token"] != true || data["token"] != nil || data["store_environment"] != "prod" {
		t.Fatalf("get: %d %v", code, body)
	}
	// A save without a token keeps it; clear_token drops it.
	do(r, "PUT", path, `{"engine":"logstore","url":"http://logs:9095","store_environment":"prod"}`)
	if string(store.rows[env].Token) != "sealed:t0ken" {
		t.Fatalf("token lost: %+v", store.rows[env])
	}
	do(r, "PUT", path, `{"engine":"logstore","url":"http://logs:9095","clear_token":true}`)
	if store.rows[env].Token != nil {
		t.Fatalf("token kept: %+v", store.rows[env])
	}
	for _, bad := range []string{
		`{"engine":"elk"}`,
		`{"engine":"logstore"}`,
		`{"engine":"logstore","url":"ftp://x"}`,
		`{"engine":"logstore","url":"http://x","store_environment":"../x"}`,
	} {
		if code, _ := do(r, "PUT", path, bad); code != 400 {
			t.Fatalf("%s: %d", bad, code)
		}
	}
	if code, _ := do(r, "PUT", path, `{"engine":"none"}`); code != 200 {
		t.Fatalf("none: %d", code)
	}
}

func TestLogsAreSearchedThroughTheEnvironmentsEngine(t *testing.T) {
	env := uuid.New()
	serve := newFakeLogsServe(t)
	store := &fakeLogEngines{rows: map[uuid.UUID]repository.LogEngine{}}
	r := logsRouter(newLogsHandler(env, store, &fakeAuditor{}))

	code, body := do(r, "GET", "/api/logs/engine", "")
	if code != 200 || body["data"].(map[string]any)["configured"] != false {
		t.Fatalf("engine: %d %v", code, body)
	}
	code, body = do(r, "GET", "/api/logs", "")
	if code != http.StatusConflict {
		t.Fatalf("unconfigured: %d %v", code, body)
	}

	store.rows[env] = repository.LogEngine{EnvironmentID: env, Engine: "logstore",
		URL: serve.srv.URL, Token: []byte("sealed:t0ken")}
	code, body = do(r, "GET", "/api/logs?route_id=orders&status=5xx&q=%2Fpay&from=2026-12-22T09:00:00Z&limit=50&cursor=1.01X&environment=other&bogus=1", "")
	if code != 200 {
		t.Fatalf("search: %d %v", code, body)
	}
	data := body["data"].(map[string]any)
	if data["next_cursor"] != "1.01X" || len(data["records"].([]any)) != 1 {
		t.Fatalf("body %v", body)
	}
	q := serve.asked[len(serve.asked)-1].URL.Query()
	// The environment is the console's (its slug), never the caller's.
	if q.Get("environment") != "production" || q.Get("route_id") != "orders" ||
		q.Get("status") != "5xx" || q.Get("q") != "/pay" || q.Get("limit") != "50" ||
		q.Get("cursor") != "1.01X" || q.Has("bogus") {
		t.Fatalf("forwarded %v", q)
	}
	// The WAF's events
	do(r, "GET", "/api/logs?waf=events&waf_profile=public&waf_rule=942100", "")
	q = serve.asked[len(serve.asked)-1].URL.Query()
	if q.Get("waf") != "events" || q.Get("waf_profile") != "public" || q.Get("waf_rule") != "942100" {
		t.Fatalf("forwarded %v", q)
	}
	// The http-callout calls
	do(r, "GET", "/api/logs?callout=rejected", "")
	if got := serve.asked[len(serve.asked)-1].URL.Query().Get("callout"); got != "rejected" {
		t.Fatalf("callout %q", got)
	}
	// The engine's own environment name wins over the slug.
	e := store.rows[env]
	e.StoreEnvironment = "prod"
	store.rows[env] = e
	do(r, "GET", "/api/logs", "")
	if got := serve.asked[len(serve.asked)-1].URL.Query().Get("environment"); got != "prod" {
		t.Fatalf("environment %q", got)
	}

	code, body = do(r, "GET", "/api/logs?status=bad", "")
	if code != 400 || !strings.Contains(body["error"].(map[string]any)["message"].(string), "bad status") {
		t.Fatalf("bad request: %d %v", code, body)
	}
	e.Token = []byte("sealed:wrong")
	store.rows[env] = e
	if code, _ := do(r, "GET", "/api/logs", ""); code != http.StatusBadGateway {
		t.Fatalf("wrong token: %d", code)
	}
	e.URL = "http://127.0.0.1:1"
	store.rows[env] = e
	if code, _ := do(r, "GET", "/api/logs", ""); code != http.StatusBadGateway {
		t.Fatalf("unreachable: %d", code)
	}
}

func TestTheLogEngineFormTestsItsConnection(t *testing.T) {
	env := uuid.New()
	serve := newFakeLogsServe(t)
	store := &fakeLogEngines{rows: map[uuid.UUID]repository.LogEngine{}}
	r := logsRouter(newLogsHandler(env, store, &fakeAuditor{}))
	path := "/api/environments/" + env.String() + "/log-engine/test"

	_, body := do(r, "POST", path, `{"url":"`+serve.srv.URL+`","token":"t0ken"}`)
	data := body["data"].(map[string]any)
	if data["success"] != true || len(data["environments"].([]any)) != 2 {
		t.Fatalf("ok: %v", body)
	}
	_, body = do(r, "POST", path, `{"url":"`+serve.srv.URL+`","token":"nope"}`)
	if body["data"].(map[string]any)["success"] != false {
		t.Fatalf("wrong token: %v", body)
	}
	// Without a token in the form, the saved one is used.
	store.rows[env] = repository.LogEngine{EnvironmentID: env, Engine: "logstore",
		URL: serve.srv.URL, Token: []byte("sealed:t0ken")}
	_, body = do(r, "POST", path, `{"url":"`+serve.srv.URL+`"}`)
	if body["data"].(map[string]any)["success"] != true {
		t.Fatalf("saved token: %v", body)
	}
}
