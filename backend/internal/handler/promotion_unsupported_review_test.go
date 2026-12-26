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
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

func TestReview128PromotionRejectsLegacySnapshot(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	var user uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	src, dst := testdb.Env(t, pool, "source"), testdb.Env(t, pool, "target")
	store := repository.NewGatewayConfigRepository(pool)
	defs := repository.NewApiDefinitionRepository(pool)
	deps := repository.NewApiDeploymentRepository(pool)
	log := zap.NewNop()
	reg := service.NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), log)
	reg.SetStore(store)
	apis := service.NewApiDefinitionService(defs, deps, reg, nil, log)
	svc := service.NewPromotionService(repository.NewPromotionRequestRepository(pool), deps, defs, apis, log)
	api, err := apis.Create(ctx, &model.CreateApiDefinitionRequest{Name: "orders", Definition: json.RawMessage(`{"name":"orders","endpoint":{"nodes":{"example:80":1}},"flows":[{"name":"get","entrypoint":{"uri":"/orders"},"policies":[]}]}`)}, &user)
	if err != nil {
		t.Fatal(err)
	}
	// Stale snapshot at the source. The editable definition is already clean.
	legacy := strings.Replace(string(api.Definition), `[]`, `[{"name":"datadog","enabled":true,"config":{}}]`, 1)
	if _, err = deps.Upsert(ctx, api.ID, src, "s", []string{"r"}, json.RawMessage(legacy), &user); err != nil {
		t.Fatal(err)
	}
	p, err := svc.Create(ctx, &model.CreatePromotionRequest{ApiDefinitionID: api.ID, SourceEnvID: src, TargetEnvID: dst}, user)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Review(ctx, p.ID, "approve", user, ""); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	h := NewPromotionHandler(svc, middleware.NewAuditLogger(repository.NewAuditRepository(pool), log))
	r.POST("/api/promotions/:id/execute", func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user); h.Execute(c) })
	w := credentialsRequest(t, r, "POST", "/api/promotions/"+p.ID.String()+"/execute", gin.H{})
	var body model.ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusUnprocessableEntity || body.Error.Code != "UNSUPPORTED_PLUGIN" || !strings.Contains(body.Error.Message, "datadog") {
		t.Errorf("execute: %d %s", w.Code, w.Body)
	}
	if got, err := svc.GetByID(ctx, p.ID); err != nil || got == nil || got.Status != model.PromotionFailed {
		t.Fatal("promotion should be failed", err)
	}
	if got, err := deps.GetByAPIAndEnv(ctx, api.ID, dst); err != nil || got != nil {
		t.Fatal("deployment created", err)
	}
	if rev, err := store.Revision(ctx, dst); err != nil || rev != 0 {
		t.Fatal("target revision", rev, err)
	}
}
