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

type eventEnvHTTP struct {
	r        *gin.Engine
	src, dst uuid.UUID
	conn, id uuid.UUID
	perms    []string
}

func newEventEnvHTTP(t *testing.T) *eventEnvHTTP {
	t.Helper()
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	f := &eventEnvHTTP{perms: []string{"kafka:read", "kafka:write", "apis:write"}}
	var user uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	f.src, f.dst = testdb.Env(t, pool, "source"), testdb.Env(t, pool, "target")
	if err := pool.QueryRow(ctx, `INSERT INTO kafka_connections(name,brokers) VALUES('k','{localhost:9092}') RETURNING id`).Scan(&f.conn); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO event_apis(name,slug,kafka_connection_id,topic_name)
		VALUES('Orders','orders',$1,'orders') RETURNING id`, f.conn).Scan(&f.id); err != nil {
		t.Fatal(err)
	}
	log := zap.NewNop()
	repo := repository.NewEventApiRepository(pool)
	reg := service.NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), log)
	reg.SetStore(repository.NewGatewayConfigRepository(pool))
	deps := repository.NewApiDeploymentRepository(pool)
	defs := repository.NewApiDefinitionRepository(pool)
	deployer := service.NewEventApiDeployer(repo, deps, reg, "", log)
	audit := middleware.NewAuditLogger(repository.NewAuditRepository(pool), log)
	promotions := service.NewPromotionService(repository.NewPromotionRequestRepository(pool), deps, defs,
		service.NewApiDefinitionService(defs, deps, reg, nil, log), log)
	promotions.UseEventApis(deployer)

	events := NewEventApiHandler(repo, deployer, audit)
	kafka := NewKafkaHandler(repository.NewKafkaConnectionRepository(pool), audit, log)
	promos := NewPromotionHandler(promotions, audit)
	f.r = gin.New()
	f.r.Use(func(c *gin.Context) {
		c.Set(string(middleware.UserIDKey), user)
		c.Set(string(middleware.PermsKey), f.perms)
	})
	f.r.POST("/event-apis", events.Create)
	f.r.GET("/event-apis/:id", events.Get)
	f.r.PUT("/event-apis/:id", events.Update)
	f.r.DELETE("/event-apis/:id", events.Delete)
	f.r.POST("/event-apis/:id/deploy", events.Deploy)
	f.r.POST("/event-apis/:id/undeploy", events.Undeploy)
	f.r.DELETE("/connections/:id", kafka.DeleteConnection)
	f.r.POST("/promotions", promos.Create)
	f.r.POST("/promotions/:id/review", promos.Review)
	f.r.POST("/promotions/:id/execute", promos.Execute)
	f.r.POST("/promotions/:id/rollback", promos.Rollback)
	return f
}

func (f *eventEnvHTTP) do(t *testing.T, method, path string, env uuid.UUID, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if env != uuid.Nil {
		req.Header.Set("X-Environment-ID", env.String())
	}
	w := httptest.NewRecorder()
	f.r.ServeHTTP(w, req)
	return w
}

func (f *eventEnvHTTP) deployments(t *testing.T) []model.EventApiDeployment {
	t.Helper()
	w := f.do(t, "GET", "/event-apis/"+f.id.String(), uuid.Nil, nil)
	var body struct {
		Data model.EventApi `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	return body.Data.Deployments
}

func errorCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body model.ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body %s", w.Body)
	}
	return body.Error.Code
}

// Deploy and undeploy act on the environment the request names.
func TestEventAPIDeploymentsHTTP(t *testing.T) {
	f := newEventEnvHTTP(t)
	path := "/event-apis/" + f.id.String()
	for _, env := range []uuid.UUID{f.src, f.dst} {
		if w := f.do(t, "POST", path+"/deploy", env, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), env.String()) {
			t.Fatalf("deploy to %s: %d %s", env, w.Code, w.Body)
		}
	}
	if d := f.deployments(t); len(d) != 2 {
		t.Fatalf("deployments %+v", d)
	}
	if w := f.do(t, "POST", path+"/undeploy", f.src, nil); w.Code != http.StatusOK {
		t.Fatalf("undeploy: %d %s", w.Code, w.Body)
	}
	if d := f.deployments(t); len(d) != 1 || d[0].EnvironmentID != f.dst {
		t.Fatalf("deployments after the source's removal %+v", d)
	}
	if w := f.do(t, "POST", path+"/deploy", uuid.New(), nil); w.Code != http.StatusNotFound || errorCode(t, w) != "ENVIRONMENT_NOT_FOUND" {
		t.Fatalf("deploy to an unknown environment: %d %s", w.Code, w.Body)
	}
	if w := f.do(t, "POST", "/event-apis/"+uuid.NewString()+"/deploy", f.src, nil); w.Code != http.StatusNotFound {
		t.Fatalf("deploy of an unknown Event API: %d %s", w.Code, w.Body)
	}

	// The slug stays while it is deployed.
	if w := f.do(t, "PUT", path, uuid.Nil, gin.H{"slug": "orders-v2"}); w.Code != http.StatusConflict || errorCode(t, w) != "SLUG_DEPLOYED" {
		t.Fatalf("slug change: %d %s", w.Code, w.Body)
	}

	// The connection is in use.
	w := f.do(t, "DELETE", "/connections/"+f.conn.String(), uuid.Nil, nil)
	if w.Code != http.StatusConflict || errorCode(t, w) != "CONNECTION_IN_USE" || !strings.Contains(w.Body.String(), "Orders") {
		t.Fatalf("delete of a connection in use: %d %s", w.Code, w.Body)
	}

	// Deleting the Event API removes its routes everywhere, then the
	// connection can go.
	if w := f.do(t, "DELETE", path, uuid.Nil, nil); w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if w := f.do(t, "DELETE", path, uuid.Nil, nil); w.Code != http.StatusNotFound {
		t.Fatalf("second delete: %d %s", w.Code, w.Body)
	}
	if w := f.do(t, "DELETE", "/connections/"+f.conn.String(), uuid.Nil, nil); w.Code != http.StatusOK {
		t.Fatalf("delete of the connection: %d %s", w.Code, w.Body)
	}
}

// Promoting an Event API takes the Event APIs' write permission too.
func TestEventAPIPromotionHTTP(t *testing.T) {
	f := newEventEnvHTTP(t)
	body := gin.H{"event_api_id": f.id, "source_env_id": f.src, "target_env_id": f.dst}
	f.perms = []string{"apis:write"}
	if w := f.do(t, "POST", "/promotions", uuid.Nil, body); w.Code != http.StatusForbidden {
		t.Fatalf("without kafka:write: %d %s", w.Code, w.Body)
	}
	f.perms = []string{"apis:write", "kafka:write"}
	w := f.do(t, "POST", "/promotions", uuid.Nil, body)
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"event_api_id":"`+f.id.String()) ||
		strings.Contains(w.Body.String(), "api_definition_id") {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var created struct {
		Data model.PromotionRequest `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	path := "/promotions/" + created.Data.ID.String()
	f.perms = []string{"apis:write"}
	for _, action := range []string{"/review", "/execute", "/rollback"} {
		if w := f.do(t, "POST", path+action, uuid.Nil, gin.H{"action": "approve"}); w.Code != http.StatusForbidden {
			t.Fatalf("%s without kafka:write: %d %s", action, w.Code, w.Body)
		}
	}
	f.perms = []string{"apis:write", "kafka:write"}
	if w := f.do(t, "POST", path+"/review", uuid.Nil, gin.H{"action": "approve"}); w.Code != http.StatusOK {
		t.Fatalf("review: %d %s", w.Code, w.Body)
	}
	if w := f.do(t, "POST", path+"/execute", uuid.Nil, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"deployed"`) {
		t.Fatalf("execute: %d %s", w.Code, w.Body)
	}
	if d := f.deployments(t); len(d) != 1 || d[0].EnvironmentID != f.dst || d[0].PromotionRequestID == nil {
		t.Fatalf("deployments after the promotion %+v", d)
	}
	if w := f.do(t, "POST", "/promotions", uuid.Nil, gin.H{"source_env_id": f.src, "target_env_id": f.dst}); w.Code != http.StatusBadRequest {
		t.Fatalf("no subject: %d %s", w.Code, w.Body)
	}
	if w := f.do(t, "POST", "/promotions", uuid.Nil, gin.H{"event_api_id": uuid.New(), "source_env_id": f.src, "target_env_id": f.dst}); w.Code != http.StatusNotFound {
		t.Fatalf("unknown Event API: %d %s", w.Code, w.Body)
	}
}
