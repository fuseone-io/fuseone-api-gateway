// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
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

func TestPromotionRollbackHTTP(t *testing.T) {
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
	api, err := apis.Create(ctx, &model.CreateApiDefinitionRequest{Name: "orders", Definition: json.RawMessage(`{"name":"orders","endpoint":{"nodes":{"approved:80":1}},"flows":[{"name":"get","entrypoint":{"uri":"/orders"},"policies":[]}]}`)}, &user)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := apis.Deploy(ctx, api.ID, src, &user); err != nil {
		t.Fatal(err)
	}
	earlier := strings.Replace(string(api.Definition), "approved:80", "earlier:80", 1)
	if _, err := apis.DeploySnapshot(ctx, api.ID, dst, &user, json.RawMessage(earlier)); err != nil {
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
	r.POST("/api/promotions/:id/rollback", func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user); h.Rollback(c) })
	path := "/api/promotions/" + p.ID.String() + "/rollback"

	// approved, not deployed: nothing to roll back
	w := credentialsRequest(t, r, "POST", path, gin.H{})
	var refused model.ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &refused); err != nil || w.Code != http.StatusConflict || refused.Error.Code != "ROLLBACK_UNAVAILABLE" {
		t.Fatalf("rollback before execute: %d %s", w.Code, w.Body)
	}
	if w := credentialsRequest(t, r, "POST", "/api/promotions/"+uuid.NewString()+"/rollback", gin.H{}); w.Code != http.StatusNotFound {
		t.Fatalf("unknown promotion: %d %s", w.Code, w.Body)
	}
	if w := credentialsRequest(t, r, "POST", "/api/promotions/x/rollback", gin.H{}); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid id: %d %s", w.Code, w.Body)
	}

	if _, err := svc.Execute(ctx, p.ID, user); err != nil {
		t.Fatal(err)
	}
	w = credentialsRequest(t, r, "POST", path, gin.H{})
	var ok struct {
		Data model.PromotionRequest `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &ok); err != nil || w.Code != http.StatusOK || ok.Data.Status != model.PromotionRolledBack {
		t.Fatalf("rollback: %d %s", w.Code, w.Body)
	}
	// what a rollback restores is the server's
	if strings.Contains(w.Body.String(), "target_previous_snapshot") || strings.Contains(w.Body.String(), "target_previous_promotion") || ok.Data.TargetPrevious == nil {
		t.Errorf("response: %s", w.Body)
	}
	if d, _ := deps.GetByAPIAndEnv(ctx, api.ID, dst); d == nil || !strings.Contains(string(d.DefinitionSnapshot), "earlier:80") {
		t.Fatalf("target deployment: %+v", d)
	}

	// the audit log has both the refusal and the rollback, with the target
	type entry struct{ status, details string }
	var got []entry
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got = nil
		rows, err := pool.Query(ctx, `SELECT status, details::text FROM audit_logs
			WHERE action = 'rollback' AND resource_type = 'promotion_request' AND resource_id = $1
			ORDER BY created_at`, p.ID.String())
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var e entry
			if err := rows.Scan(&e.status, &e.details); err != nil {
				t.Fatal(err)
			}
			got = append(got, e)
		}
		rows.Close()
		if len(got) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(got) != 2 || got[0].status != "error" || got[1].status != "success" {
		t.Fatalf("audit entries: %+v", got)
	}
	for _, e := range got {
		if !strings.Contains(e.details, api.ID.String()) || !strings.Contains(e.details, dst.String()) {
			t.Errorf("audit details: %s", e.details)
		}
	}
}

func TestReview156RollbackHTTP(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	var user uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	src, dst := testdb.Env(t, pool, "src"), testdb.Env(t, pool, "dst")
	log := zap.NewNop()
	reg := service.NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), log)
	reg.SetStore(repository.NewGatewayConfigRepository(pool))
	defs := repository.NewApiDefinitionRepository(pool)
	deps := repository.NewApiDeploymentRepository(pool)
	apis := service.NewApiDefinitionService(defs, deps, reg, nil, log)
	svc := service.NewPromotionService(repository.NewPromotionRequestRepository(pool), deps, defs, apis, log)
	h := NewPromotionHandler(svc, middleware.NewAuditLogger(repository.NewAuditRepository(pool), log))
	r := gin.New()
	r.POST("/api/promotions/:id/rollback", func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user); h.Rollback(c) })
	t.Run("unknown attempt is audited", func(t *testing.T) {
		id := uuid.NewString()
		w := credentialsRequest(t, r, "POST", "/api/promotions/"+id+"/rollback", gin.H{})
		if w.Code != 404 {
			t.Fatal(w.Code)
		}
		for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			var ok bool
			if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM audit_logs WHERE action='rollback' AND resource_type='promotion_request' AND resource_id=$1 AND status='error')`, id).Scan(&ok); err != nil {
				t.Fatal(err)
			}
			if ok {
				return
			}
		}
		t.Fatal("missing audit entry for 404")
	})
	t.Run("invalid GraphQL snapshot", func(t *testing.T) {
		api, err := apis.Create(ctx, &model.CreateApiDefinitionRequest{Name: "orders", Definition: json.RawMessage(`{"name":"orders","endpoint":{"nodes":{"approved:80":1}},"flows":[{"name":"get","entrypoint":{"uri":"/orders"},"policies":[]}]}`)}, &user)
		if err != nil {
			t.Fatal(err)
		}
		for _, env := range []uuid.UUID{src, dst} {
			if _, err := apis.Deploy(ctx, api.ID, env, &user); err != nil {
				t.Fatal(err)
			}
		}
		p, err := svc.Create(ctx, &model.CreatePromotionRequest{ApiDefinitionID: api.ID, SourceEnvID: src, TargetEnvID: dst}, user)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = svc.Review(ctx, p.ID, "approve", user, ""); err != nil {
			t.Fatal(err)
		}
		if _, err = svc.Execute(ctx, p.ID, user); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `UPDATE promotion_requests SET target_previous_snapshot=jsonb_set(target_previous_snapshot,'{flows,0,entrypoint,graphql}','{"operation":"invalid"}') WHERE id=$1`, p.ID); err != nil {
			t.Fatal(err)
		}
		w := credentialsRequest(t, r, "POST", "/api/promotions/"+p.ID.String()+"/rollback", gin.H{})
		if w.Code != 422 || !strings.Contains(w.Body.String(), "GRAPHQL_MATCH_") {
			t.Fatalf("wanted GraphQL 422, got %d %s", w.Code, w.Body)
		}
		if got, err := svc.GetByID(ctx, p.ID); err != nil || got.Status != model.PromotionDeployed {
			t.Fatal("failed rollback changed status")
		}
	})
}
