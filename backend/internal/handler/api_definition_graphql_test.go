// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// A GraphQL filter the gateway cannot apply is the user's to change: 422,
// not 500.
func TestDeployWithInvalidGraphQLMatchingIsUnprocessable(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	env := testdb.Env(t, pool, "gql")
	reg := service.NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), zap.NewNop())
	reg.SetStore(repository.NewGatewayConfigRepository(pool))
	defs := repository.NewApiDefinitionRepository(pool)
	svc := service.NewApiDefinitionService(defs, repository.NewApiDeploymentRepository(pool), reg, nil, zap.NewNop())
	h := NewApiDefinitionHandler(svc, middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop()))
	api := &model.ApiDefinition{Name: "example", SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"example","endpoint":{"nodes":{"example:80":1}},"flows":[{"id":"f1","name":"query",` +
			`"entrypoint":{"uri":"/graphql","methods":["POST"],"graphql":{"operation":"subscription"}},"policies":[]}]}`)}
	if err := defs.Create(ctx, api); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(middleware.EnvironmentIDKey, env) })
	r.POST("/api/apis/:id/deploy", h.Deploy)
	w := credentialsRequest(t, r, "POST", "/api/apis/"+api.ID.String()+"/deploy", map[string]any{})
	if w.Code != 422 || !strings.Contains(w.Body.String(), "GRAPHQL_MATCH_INVALID") || !strings.Contains(w.Body.String(), "subscription") {
		t.Fatalf("deploy: %d %s", w.Code, w.Body)
	}
}

// A policy whose plugin the gateway does not run is the user's to change too.
func TestDeployWithUnsupportedPluginIsUnprocessable(t *testing.T) {
	pool, _ := testdb.Pool(t)
	ctx := context.Background()
	env := testdb.Env(t, pool, "unsupported")
	reg := service.NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), zap.NewNop())
	reg.SetStore(repository.NewGatewayConfigRepository(pool))
	defs := repository.NewApiDefinitionRepository(pool)
	svc := service.NewApiDefinitionService(defs, repository.NewApiDeploymentRepository(pool), reg, nil, zap.NewNop())
	h := NewApiDefinitionHandler(svc, middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop()))
	api := &model.ApiDefinition{Name: "example", SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"example","endpoint":{"nodes":{"example:80":1}},"flows":[{"id":"f1","name":"fn",` +
			`"entrypoint":{"uri":"/fn","methods":["POST"]},"policies":[{"name":"aws-lambda","enabled":true,"config":{}}]}]}`)}
	if err := defs.Create(ctx, api); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(middleware.EnvironmentIDKey, env) })
	r.POST("/api/apis/:id/deploy", h.Deploy)
	w := credentialsRequest(t, r, "POST", "/api/apis/"+api.ID.String()+"/deploy", map[string]any{})
	if w.Code != 422 || !strings.Contains(w.Body.String(), "UNSUPPORTED_PLUGIN") || !strings.Contains(w.Body.String(), "aws-lambda") {
		t.Fatalf("deploy: %d %s", w.Code, w.Body)
	}
}
