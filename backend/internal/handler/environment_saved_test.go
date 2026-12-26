// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// An environment created, or changed, is handed to what follows a save
// (the platform's policies), as saved.
func TestASavedEnvironmentIsHandedOn(t *testing.T) {
	pool, _ := testdb.Pool(t)
	var user uuid.UUID
	if err := pool.QueryRow(context.Background(), `SELECT id FROM users LIMIT 1`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	h := NewEnvironmentHandler(repository.NewEnvironmentRepository(pool),
		middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop()), zap.NewNop())
	var mu sync.Mutex
	var saved []model.Environment
	h.OnSaved(func(_ context.Context, env model.Environment) {
		mu.Lock()
		defer mu.Unlock()
		saved = append(saved, env)
	})
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user) })
	r.POST("/environments", h.Create)
	r.PUT("/environments/:id", h.Update)
	send := func(method, path, body string) {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, bytes.NewBufferString(body)))
		if w.Code != http.StatusCreated && w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
	}

	send(http.MethodPost, "/environments", `{"name":"Edge","slug":"edge","engine":"fuseone-gw"}`)
	mu.Lock()
	if len(saved) != 1 || saved[0].Slug != "edge" || saved[0].Engine != "fuseone-gw" || saved[0].ID == uuid.Nil {
		t.Fatalf("after create: %+v", saved)
	}
	id := saved[0].ID
	mu.Unlock()

	send(http.MethodPut, "/environments/"+id.String(), `{"metrics_url":"http://edge-gw:9091/metrics"}`)
	mu.Lock()
	defer mu.Unlock()
	if len(saved) != 2 || saved[1].ID != id || saved[1].MetricsURL != "http://edge-gw:9091/metrics" {
		t.Fatalf("after update: %+v", saved)
	}
}
