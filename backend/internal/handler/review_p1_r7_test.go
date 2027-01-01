// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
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

// Exercise the same approved preview over HTTP before and after the
// target adheres. No refusal may replace the deployment or consume approval.
func TestReviewP1R7PreviewHTTP(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	var user uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users WHERE username = 'admin'").Scan(&user); err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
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
	must(err)
	gold, err := plans.CreatePlan(ctx, user, api.ID, service.PlanInput{Slug: "gold", Security: model.PlanSecurityAPIKey, Name: "Gold"})
	must(err)
	gold, err = plans.PublishPlan(ctx, user, gold.ID, gold.Version)
	must(err)
	store.SetChangeGuard(apis.CheckAdheredAPIs)
	for _, env := range []uuid.UUID{src, dst} {
		must(plans.AcceptOfflineWindow(ctx, user, env, 15*time.Minute))
	}
	_, err = apis.Adhere(ctx, api.ID, src, &user)
	must(err)
	approve := func() *model.PromotionRequest {
		t.Helper()
		req, err := svc.Create(ctx, &model.CreatePromotionRequest{ApiDefinitionID: api.ID, SourceEnvID: src, TargetEnvID: dst}, user)
		must(err)
		res, err := svc.Review(ctx, req.ID, "approve", user, "")
		must(err)
		return res
	}
	r := gin.New()
	h := NewPromotionHandler(svc, middleware.NewAuditLogger(repository.NewAuditRepository(pool), log))
	r.POST("/api/promotions/:id/execute", func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user); h.Execute(c) })
	preview := approve()
	state := func() (*model.ApiDeployment, *repository.DeploymentPlans) {
		t.Helper()
		d, err := deps.GetByAPIAndEnv(ctx, api.ID, dst)
		must(err)
		_, plans, err := deps.DeploymentState(ctx, api.ID, dst)
		must(err)
		return d, plans
	}
	check := func(want string) {
		t.Helper()
		before, prior := state()
		w := credentialsRequest(t, r, "POST", "/api/promotions/"+preview.ID.String()+"/execute", gin.H{})
		var refused model.ErrorResponse
		must(json.Unmarshal(w.Body.Bytes(), &refused))
		got, err := svc.GetByID(ctx, preview.ID)
		must(err)
		after, now := state()
		same := reflect.DeepEqual(before, after) && reflect.DeepEqual(prior, now)
		t.Logf("HTTP %d %s, status=%s, target unchanged=%t", w.Code, refused.Error.Code, got.Status, same)
		if w.Code != http.StatusConflict || refused.Error.Code != want || got.Status != model.PromotionApproved || !same {
			t.Fatalf("expected recoverable %s with unchanged target", want)
		}
	}
	check("PROMOTION_PLANS")
	_, err = apis.Adhere(ctx, api.ID, dst, &user)
	must(err)
	check("PROMOTION_REVIEW_STALE")
	check("PROMOTION_REVIEW_STALE")
	fresh := approve()
	w := credentialsRequest(t, r, "POST", "/api/promotions/"+fresh.ID.String()+"/execute", gin.H{})
	d, served := state()
	if w.Code != http.StatusOK || d == nil || d.PromotionRequestID == nil || *d.PromotionRequestID != fresh.ID || served == nil || len(served.Pairs) != 1 || served.Pairs[0].Plan != gold.ID {
		t.Fatalf("fresh promotion: HTTP %d, target=%+v", w.Code, served)
	}
	t.Log("fresh request: HTTP 200, deployed with gold")
}
