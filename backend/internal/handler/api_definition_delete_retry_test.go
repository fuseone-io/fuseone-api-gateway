// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

type deleteRetryStore struct {
	service.AdminStore
	onServiceDelete func(uuid.UUID) error
}

func (s deleteRetryStore) Write(ctx context.Context, env uuid.UUID, w repository.Write) (int64, error) {
	if w.Delete && w.Kind == "services" {
		if err := s.onServiceDelete(env); err != nil {
			return 0, err
		}
	}
	return s.AdminStore.Write(ctx, env, w)
}

func TestDeleteAPIHTTPRetry(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		code   string
	}{
		{"concurrent_deploy", http.StatusConflict, "CONCURRENT_DEPLOYMENT"},
		{"second_environment_fails", http.StatusInternalServerError, "DB_ERROR"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pool, _ := testdb.Pool(t)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			var user uuid.UUID
			if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
				t.Fatal(err)
			}
			src, dst := testdb.Env(t, pool, "source"), testdb.Env(t, pool, "target")
			store := repository.NewGatewayConfigRepository(pool)
			deps := repository.NewApiDeploymentRepository(pool)
			defs := repository.NewApiDefinitionRepository(pool)
			reg := service.NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), zap.NewNop())
			reg.SetStore(store)
			svc := service.NewApiDefinitionService(defs, deps, reg, nil, zap.NewNop())
			api, err := svc.Create(ctx, &model.CreateApiDefinitionRequest{Name: "orders", Definition: json.RawMessage(`{"name":"orders","endpoint":{"nodes":{"example:80":1}},"flows":[{"id":"f1","name":"list","entrypoint":{"uri":"/orders","methods":["GET"]}}]}`)}, &user)
			if err != nil {
				t.Fatal(err)
			}
			deploy := func(env uuid.UUID) {
				t.Helper()
				if _, err := svc.Deploy(ctx, api.ID, env, &user); err != nil {
					t.Fatal(err)
				}
			}
			deploy(src)
			conflict := tt.status == http.StatusConflict
			if !conflict {
				deploy(dst)
			}
			var removed, retained uuid.UUID
			reg.SetStore(deleteRetryStore{store, func(env uuid.UUID) error {
				if removed == uuid.Nil {
					removed = env
					if conflict {
						// A separate request publishes in the new environment
						// after the delete handler has listed the deployments.
						deploy(dst)
						retained = dst
					}
				} else if retained == uuid.Nil {
					retained = env
					return errors.New("second environment unavailable")
				}
				return nil
			}})
			h := NewApiDefinitionHandler(svc, middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop()))
			r := gin.New()
			r.DELETE("/api/apis/:id", func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user); h.Delete(c) })
			remove := func(status int, code string) {
				t.Helper()
				w := httptest.NewRecorder()
				r.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodDelete, "/api/apis/"+api.ID.String(), nil))
				var body model.ErrorResponse
				if w.Code != status || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Error.Code != code {
					t.Fatalf("want %d %s, got %d %s", status, code, w.Code, w.Body)
				}
			}
			check := func(env uuid.UUID, want int) {
				t.Helper()
				d, err := deps.GetByAPIAndEnv(ctx, api.ID, env)
				if err != nil || (d != nil) != (want == 1) {
					t.Fatalf("deployment in %v: present=%t, err=%v", env, d != nil, err)
				}
				for _, kind := range []string{"routes", "services"} {
					rows, err := store.List(ctx, env, kind)
					if err != nil || len(rows) != want {
						t.Fatalf("%s in %v: want %d, got %d, err=%v", kind, env, want, len(rows), err)
					}
				}
			}
			remove(tt.status, tt.code)
			if removed == uuid.Nil || retained == uuid.Nil || removed == retained {
				t.Fatal("did not exercise both environments")
			}
			check(removed, 0)
			check(retained, 1)
			if def, err := defs.GetByID(ctx, api.ID); err != nil || def == nil {
				t.Fatal("definition missing before retry", err)
			}
			remove(http.StatusOK, "")
			check(src, 0)
			check(dst, 0)
			if def, err := defs.GetByID(ctx, api.ID); err != nil || def != nil {
				t.Fatal("definition remains after retry", err)
			}
		})
	}
}
