// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"errors"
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

type noticeDeployments struct {
	*repository.ApiDeploymentRepository
	fail  bool
	calls int
}

func (d *noticeDeployments) ListByAPI(ctx context.Context, id uuid.UUID) ([]model.ApiDeployment, error) {
	d.calls++
	if d.fail {
		return nil, errors.New("deployment lookup unavailable")
	}
	return d.ApiDeploymentRepository.ListByAPI(ctx, id)
}

type noticeClients map[uuid.UUID]*service.APISIXClient

func (c noticeClients) GetClient(_ context.Context, id uuid.UUID) (*service.APISIXClient, error) {
	return c[id], nil
}

func TestSubscriptionNoticeHTTP(t *testing.T) {
	for _, tc := range []struct {
		name           string
		fail, partial  bool
		manual, failed int
	}{
		{"manual", false, false, 1, 0},
		{"lookup_error", true, false, 0, 0},
		{"manual_and_failure", false, true, 1, 1},
		{"lookup_error_and_failure", true, true, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pool, _ := testdb.Pool(t)
			env := testdb.Env(t, pool, "manual")
			var api, user uuid.UUID
			if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
				t.Fatal(err)
			}
			if err := pool.QueryRow(ctx, "INSERT INTO api_definitions (name,definition) VALUES ('notice','{}') RETURNING id").Scan(&api); err != nil {
				t.Fatal(err)
			}
			dep := &noticeDeployments{ApiDeploymentRepository: repository.NewApiDeploymentRepository(pool), fail: tc.fail}
			envs := []uuid.UUID{env}
			if tc.partial {
				envs = append(envs, testdb.Env(t, pool, "unavailable"))
			}
			for _, id := range envs {
				if _, err := dep.Upsert(ctx, api, id, "svc", []string{"r"}, json.RawMessage(`{}`), nil); err != nil {
					t.Fatal(err)
				}
			}
			store := repository.NewGatewayConfigRepository(pool)
			if _, err := store.Put(ctx, env, "consumers", "alice", json.RawMessage(`{"username":"alice","group_id":"silver"}`)); err != nil {
				t.Fatal(err)
			}
			log := zap.NewNop()
			clients := noticeClients{env: service.NewStoreAdminClient(store, env, nil, log)}
			subs := repository.NewSubscriptionRepository(pool)
			svc := service.NewSubscriptionService(subs, dep, repository.NewEnvironmentRepository(pool), clients, log)
			sub, err := svc.Create(ctx, &model.CreateSubscriptionRequest{ConsumerUsername: "alice", ApiDefinitionID: api, PlanID: "gold"}, user)
			if err != nil {
				t.Fatal(err)
			}
			h := NewSubscriptionHandler(svc, middleware.NewAuditLogger(repository.NewAuditRepository(pool), log))
			r := gin.New()
			r.Use(func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user); c.Next() })
			r.POST("/:id/review", h.Review)
			r.POST("/:id/suspend", h.Suspend)
			r.POST("/:id/reactivate", h.Reactivate)
			r.POST("/:id/revoke", h.Revoke)
			check := func(path, status string, manual, failed int) {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, "/"+sub.ID.String()+"/"+path, strings.NewReader(`{"action":"approve"}`))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				var resp struct {
					Data   model.Subscription `json:"data"`
					Manual int                `json:"plan_left_manual"`
					Failed int                `json:"plan_sync_failed"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				if w.Code != http.StatusOK || resp.Data.Status != status || resp.Manual != manual || resp.Failed != failed {
					t.Fatalf("%s: status=%d body=%s", path, w.Code, w.Body.String())
				}
			}
			check("review", "active", tc.manual, tc.failed)
			check("suspend", "suspended", 0, 0)
			check("reactivate", "active", tc.manual, tc.failed)
			check("revoke", "revoked", 0, 0)
			if dep.calls != 2 {
				t.Fatalf("expected a deployment lookup for approval and reactivation, got %d", dep.calls)
			}
			body, found, err := store.Get(ctx, env, "consumers", "alice")
			if err != nil || !found || !strings.Contains(string(body), "silver") {
				t.Fatalf("manual group changed: %v %v", found, err)
			}
		})
	}
}
