// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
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

// An API definition that does not exist is not found, whatever the request
// does with it; what the gateway configuration refuses of a deployment is
// the definition's to change: neither is a failure of the server.
func TestApiDefinitionRefusalsAreTheClients(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	env := testdb.Env(t, pool, "refusals")
	reg := service.NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), zap.NewNop())
	reg.SetStore(repository.NewGatewayConfigRepository(pool))
	defs := repository.NewApiDefinitionRepository(pool)
	svc := service.NewApiDefinitionService(defs, repository.NewApiDeploymentRepository(pool), reg, nil, zap.NewNop())
	h := NewApiDefinitionHandler(svc, middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop()))
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(middleware.EnvironmentIDKey, env) })
	r.POST("/api/apis/:id/deploy", h.Deploy)
	r.DELETE("/api/apis/:id", h.Delete)
	r.GET("/api/apis/:id/deployments", h.ListDeployments)

	missing := uuid.NewString()
	for _, req := range []struct{ method, path string }{
		{"POST", "/api/apis/" + missing + "/deploy"},
		{"DELETE", "/api/apis/" + missing},
		{"GET", "/api/apis/" + missing + "/deployments"},
	} {
		if w := credentialsRequest(t, r, req.method, req.path, map[string]any{}); w.Code != 404 || !strings.Contains(w.Body.String(), "NOT_FOUND") {
			t.Errorf("%s %s: %d %s", req.method, req.path, w.Code, w.Body)
		}
	}

	api := &model.ApiDefinition{Name: "example", SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"example","endpoint":{"nodes":{"example:80":1}},"flows":[{"id":"f1","name":"offices",` +
			`"entrypoint":{"uri":"/offices","methods":["GET"]},"policies":[{"name":"ip-restriction","enabled":true,` +
			`"config":{"whitelist":["$list://no-such-list"]}}]}]}`)}
	if err := defs.Create(ctx, api); err != nil {
		t.Fatal(err)
	}
	w := credentialsRequest(t, r, "POST", "/api/apis/"+api.ID.String()+"/deploy", map[string]any{})
	if w.Code != 422 || !strings.Contains(w.Body.String(), "GATEWAY_REFUSED") || !strings.Contains(w.Body.String(), "no-such-list") {
		t.Fatalf("deploy: %d %s", w.Code, w.Body)
	}
}
