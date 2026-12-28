// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

func permissionsRouter(t *testing.T) (*gin.Engine, uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	var user, conn uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO kafka_connections(name,brokers) VALUES('k','{localhost:9092}') RETURNING id`).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	ids := make([]uuid.UUID, 2)
	for i, slug := range []string{"orders", "payments"} {
		if err := pool.QueryRow(ctx, `INSERT INTO event_apis(name,slug,kafka_connection_id,topic_name)
 VALUES($1,$1,$2,'events') RETURNING id`, slug, conn).Scan(&ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	log := zap.NewNop()
	h := NewEventApiPermissionHandler(repository.NewEventApiPermissionRepository(pool),
		middleware.NewAuditLogger(repository.NewAuditRepository(pool), log))
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user) })
	r.GET("/event-apis/:id/permissions", h.List)
	r.POST("/event-apis/:id/permissions", h.Upsert)
	r.DELETE("/event-apis/:id/permissions/:permId", h.Delete)
	return r, ids[0], ids[1]
}

func TestPermissionUpsertContract(t *testing.T) {
	r, orders, _ := permissionsRouter(t)
	path := "/event-apis/" + orders.String() + "/permissions"

	w := credentialsRequest(t, r, "POST", path, gin.H{"consumer_name": "alice", "can_produce": true})
	if w.Code != http.StatusOK {
		t.Fatalf("upsert: %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "rate_") {
		t.Errorf("the answer still has rate fields: %s", w.Body)
	}

	// Rate limits were never enforced here: say where they are set.
	for _, field := range []string{"rate_limit", "rate_window_sec"} {
		w = credentialsRequest(t, r, "POST", path, gin.H{"consumer_name": "alice", field: 10})
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "limit-count") {
			t.Errorf("%s: %d %s", field, w.Code, w.Body)
		}
	}

	// A name no consumer can have would never match.
	for _, name := range []string{"", " alice", "alice ", "al ice", "alice/1", strings.Repeat("a", 101)} {
		w = credentialsRequest(t, r, "POST", path, gin.H{"consumer_name": name})
		if w.Code != http.StatusBadRequest {
			t.Errorf("consumer %q: %d %s", name, w.Code, w.Body)
		}
	}
	for _, name := range []string{"bob_2", "svc-billing", "A9"} {
		w = credentialsRequest(t, r, "POST", path, gin.H{"consumer_name": name})
		if w.Code != http.StatusOK {
			t.Errorf("consumer %q: %d %s", name, w.Code, w.Body)
		}
	}
}

func TestPermissionDeleteStaysInItsEventAPI(t *testing.T) {
	r, orders, payments := permissionsRouter(t)
	w := credentialsRequest(t, r, "POST", "/event-apis/"+orders.String()+"/permissions", gin.H{"consumer_name": "alice"})
	var created struct {
		Data struct {
			ID uuid.UUID `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.Data.ID == uuid.Nil {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}

	w = credentialsRequest(t, r, "DELETE", "/event-apis/"+payments.String()+"/permissions/"+created.Data.ID.String(), nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("delete through another Event API: %d %s", w.Code, w.Body)
	}
	w = credentialsRequest(t, r, "GET", "/event-apis/"+orders.String()+"/permissions", nil)
	if !strings.Contains(w.Body.String(), created.Data.ID.String()) {
		t.Fatalf("rule gone after a refused delete: %s", w.Body)
	}
	w = credentialsRequest(t, r, "DELETE", "/event-apis/"+orders.String()+"/permissions/"+created.Data.ID.String(), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	w = credentialsRequest(t, r, "DELETE", "/event-apis/"+orders.String()+"/permissions/"+created.Data.ID.String(), nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("second delete: %d %s", w.Code, w.Body)
	}
}
