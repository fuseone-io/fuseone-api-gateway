// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

type wsSettings struct {
	Publish bool     `json:"websocket_publish"`
	Origins []string `json:"websocket_allowed_origins"`
}

// The WebSocket publish switch and the allowed origins, through the HTTP
// contract: origins are stored as browsers send them, or refused.
func TestEventAPIWebSocketSettings(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	var conn uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO kafka_connections(name,brokers) VALUES('k','{localhost:9092}') RETURNING id`).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	log := zap.NewNop()
	repo := repository.NewEventApiRepository(pool)
	reg := service.NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), log)
	reg.SetStore(repository.NewGatewayConfigRepository(pool))
	h := NewEventApiHandler(repo, service.NewEventApiDeployer(repo, repository.NewApiDeploymentRepository(pool), reg, "", log), middleware.NewAuditLogger(repository.NewAuditRepository(pool), log))
	r := gin.New()
	r.POST("/events", h.Create)
	r.PUT("/events/:id", h.Update)
	r.GET("/events/:id", h.Get)

	settings := func(t *testing.T, method, path string, body gin.H) (int, wsSettings, string) {
		t.Helper()
		w := credentialsRequest(t, r, method, path, body)
		var out struct {
			Data struct {
				ID uuid.UUID `json:"id"`
				wsSettings
			} `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if out.Data.ID != uuid.Nil {
			path = "/events/" + out.Data.ID.String()
		}
		return w.Code, out.Data.wsSettings, path
	}
	base := func(slug string) gin.H {
		return gin.H{"name": slug, "slug": slug, "kafka_connection_id": conn, "topic_name": "t", "websocket_enabled": true}
	}

	// Defaults: no publishing, no other origin; an empty list, not null.
	code, got, _ := settings(t, "POST", "/events", base("plain"))
	if code != http.StatusCreated || got.Publish || got.Origins == nil || len(got.Origins) != 0 {
		t.Fatalf("defaults: %d %+v", code, got)
	}

	body := base("ws")
	body["websocket_publish"] = true
	body["websocket_allowed_origins"] = []string{" HTTPS://App.Example.com:443/ ", "http://localhost:3000", "https://app.example.com"}
	code, got, path := settings(t, "POST", "/events", body)
	want := wsSettings{true, []string{"https://app.example.com", "http://localhost:3000"}}
	if code != http.StatusCreated || !reflect.DeepEqual(got, want) {
		t.Fatalf("create: %d %+v", code, got)
	}
	if _, got, _ = settings(t, "GET", path, nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("read back: %+v", got)
	}

	// A partial update keeps both; an invalid list changes nothing.
	if code, got, _ = settings(t, "PUT", path, gin.H{"name": "renamed"}); code != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Fatalf("partial update: %d %+v", code, got)
	}
	bad := gin.H{"websocket_allowed_origins": []string{"https://ok.example.com", "*"}, "websocket_publish": false}
	if code, _, _ = settings(t, "PUT", path, bad); code != http.StatusBadRequest {
		t.Fatalf("invalid update: %d", code)
	}
	if _, got, _ = settings(t, "GET", path, nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("after the invalid update: %+v", got)
	}
	code, got, _ = settings(t, "PUT", path, gin.H{"websocket_publish": false, "websocket_allowed_origins": []string{}})
	if code != http.StatusOK || got.Publish || got.Origins == nil || len(got.Origins) != 0 {
		t.Fatalf("cleared: %d %+v", code, got)
	}

	body = base("bad")
	body["websocket_allowed_origins"] = []string{"https://app.example.com/path"}
	if code, _, _ = settings(t, "POST", "/events", body); code != http.StatusBadRequest {
		t.Fatalf("invalid create: %d", code)
	}
}

func TestNormalizeWebSocketOrigins(t *testing.T) {
	for in, want := range map[string]string{
		"https://app.example.com":       "https://app.example.com",
		"HTTPS://APP.Example.COM/":      "https://app.example.com",
		"  http://localhost:3000  ":     "http://localhost:3000",
		"http://example.com:80":         "http://example.com",
		"https://example.com:443":       "https://example.com",
		"http://example.com:443":        "http://example.com:443",
		"https://xn--bcher-kva.example": "https://xn--bcher-kva.example",
		"http://127.0.0.1:8080":         "http://127.0.0.1:8080",
		"http://[::1]:3000":             "http://[::1]:3000",
		"https://[2001:DB8::1]":         "https://[2001:db8::1]",
	} {
		got, err := normalizeWebSocketOrigins([]string{in})
		if err != nil || len(got) != 1 || got[0] != want {
			t.Errorf("%q: %v %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", " ", "*", "null", "app.example.com", "//app.example.com",
		"ws://app.example.com", "file:///tmp", "https://*.example.com",
		"https://app.example.com/path", "https://app.example.com?x=1",
		"https://app.example.com#top", "https://user@app.example.com",
		"https://app.example.com:0", "https://app.example.com:65536",
		"https://app.example.com:http", "https://bücher.example",
		"https://app_example.com", "https://-app.example.com", "https://app..example.com",
		"https://[::1", "https://" + strings.Repeat("a", 250) + ".com",
	} {
		if got, err := normalizeWebSocketOrigins([]string{in}); err == nil {
			t.Errorf("%q accepted as %v", in, got)
		}
	}
	many := make([]string, maxWebSocketOrigins+1)
	for i := range many {
		many[i] = "https://h" + strings.Repeat("x", i) + ".example.com"
	}
	if _, err := normalizeWebSocketOrigins(many); err == nil {
		t.Errorf("%d origins accepted", len(many))
	}
	if got, err := normalizeWebSocketOrigins(nil); err != nil || got == nil || len(got) != 0 {
		t.Errorf("nil: %v %v", got, err)
	}
}
