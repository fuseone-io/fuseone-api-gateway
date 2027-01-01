// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// A promotion that would take an adhered target back to legacy is a
// conflict the operator resolves, not a bad request.
func TestAPromotionThatDoesNotFitTheTargetsPlansIsAConflict(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	var user uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users WHERE username = 'admin'").Scan(&user); err != nil {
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
	plans := service.NewPlanService(repository.NewPlanRepository(pool))
	svc := service.NewPromotionService(repository.NewPromotionRequestRepository(pool), deps, defs, apis, log)
	api, err := apis.Create(ctx, &model.CreateApiDefinitionRequest{Name: "orders", Definition: json.RawMessage(`{"name":"orders","endpoint":{"nodes":{"backend:80":1}},"flows":[{"id":"f1","name":"get","entrypoint":{"uri":"/orders"},"policies":[]}]}`)}, &user)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := apis.Deploy(ctx, api.ID, src, &user); err != nil {
		t.Fatal(err)
	}
	if err := plans.AcceptOfflineWindow(ctx, user, dst, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := apis.Adhere(ctx, api.ID, dst, &user); err != nil {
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
	var refused model.ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &refused); err != nil || w.Code != http.StatusConflict || refused.Error.Code != "PROMOTION_PLANS" {
		t.Fatalf("execute: %d %s", w.Code, w.Body)
	}
	if got, err := svc.GetByID(ctx, p.ID); err != nil || got.Status != model.PromotionApproved {
		t.Fatalf("the promotion is no longer approved: %v %v", got, err)
	}
}
