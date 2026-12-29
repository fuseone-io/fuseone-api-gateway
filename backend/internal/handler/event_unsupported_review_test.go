// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

func TestReview128EventRedeploy(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	var user, conn, id uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO kafka_connections(name,brokers) VALUES('k','{localhost:9092}') RETURNING id`).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO event_apis(name,slug,kafka_connection_id,topic_name,sse_enabled,plugins)
   VALUES('Seed','seed',$1,'events',false,'{"key-auth":{}}') RETURNING id`, conn).Scan(&id); err != nil {
		t.Fatal(err)
	}
	env := testdb.Env(t, pool, "events")
	log := zap.NewNop()
	repo := repository.NewEventApiRepository(pool)
	store := repository.NewGatewayConfigRepository(pool)
	reg := service.NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), log)
	reg.SetStore(store)
	h := NewEventApiHandler(repo, service.NewEventApiDeployer(repo, repository.NewApiDeploymentRepository(pool), reg, "", log), middleware.NewAuditLogger(repository.NewAuditRepository(pool), log))
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(string(middleware.UserIDKey), user)
		c.Request.Header.Set("X-Environment-ID", env.String())
	})
	r.PUT("/events/:id", h.Update)
	r.POST("/events/:id/deploy", h.Deploy)
	path := "/events/" + id.String()
	deploy := func(status int) {
		t.Helper()
		w := credentialsRequest(t, r, "POST", path+"/deploy", gin.H{})
		var body model.ErrorResponse
		err := json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != status || err != nil || (status == 422 && (body.Error.Code != "UNSUPPORTED_PLUGIN" || !strings.Contains(body.Error.Message, "aws-lambda"))) {
			t.Errorf("deploy: HTTP %d code=%q message=%q, want %d", w.Code, body.Error.Code, body.Error.Message, status)
		}
	}
	deploy(http.StatusOK)
	before, err := store.List(ctx, env, "routes")
	if err != nil || len(before) != 1 || !bytes.Contains(before[0], []byte(`"key-auth"`)) {
		t.Fatal("missing initial route", err)
	}
	original, err := repo.GetByID(ctx, id)
	if err != nil || original == nil {
		t.Fatal(err)
	}
	rev, err := store.Revision(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"plugins", "apisix_plugins"} {
		w := credentialsRequest(t, r, "PUT", path, gin.H{key: gin.H{"aws-lambda": gin.H{}}})
		if w.Code != http.StatusOK {
			t.Fatal("saving config", w.Code)
		}
		deploy(http.StatusUnprocessableEntity)
		current, err := repo.GetByID(ctx, id)
		if err != nil || current == nil || len(current.Deployments) != 1 || !bytes.Equal(current.Deployments[0].RouteIDs, original.Deployments[0].RouteIDs) {
			t.Errorf("%s: deployment IDs changed", key)
		}
		after, err := store.List(ctx, env, "routes")
		if err != nil || len(after) != 1 {
			t.Fatal(err, len(after))
		}
		if !bytes.Equal(before[0], after[0]) {
			t.Errorf("%s: route replaced, aws-lambda=%t", key, bytes.Contains(after[0], []byte(`"aws-lambda"`)))
		}
		if got, err := store.Revision(ctx, env); err != nil || got != rev {
			t.Errorf("revision %d -> %d", rev, got)
		}
	}
	w := credentialsRequest(t, r, "PUT", path, gin.H{"plugins": gin.H{"aws-lambda": gin.H{"_meta": gin.H{"disable": true}}}})
	if w.Code != http.StatusOK {
		t.Fatal("saving disabled plugin", w.Code)
	}
	deploy(http.StatusOK)
}
