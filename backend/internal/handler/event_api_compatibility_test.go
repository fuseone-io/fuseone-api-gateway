// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// The auth middleware stores a uuid.UUID in the request context.
// Exercise the HTTP contract through to the routes the data plane gets.
func TestEventAPIPluginTransition(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	var user, conn, env, id uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, "SELECT id FROM environments WHERE is_default").Scan(&env); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO kafka_connections(name,brokers) VALUES('k','{localhost:9092}') RETURNING id`).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO event_apis(name,slug,kafka_connection_id,topic_name,sse_enabled,plugins)
 VALUES('Seed','seed',$1,'events',false,'{"key-auth":{}}') RETURNING id`, conn).Scan(&id); err != nil {
		t.Fatal(err)
	}
	log := zap.NewNop()
	repo := repository.NewEventApiRepository(pool)
	configs := repository.NewGatewayConfigRepository(pool)
	reg := service.NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), log)
	reg.SetStore(configs)
	h := NewEventApiHandler(repo, service.NewEventApiDeployer(repo, repository.NewApiDeploymentRepository(pool), reg, "", log), middleware.NewAuditLogger(repository.NewAuditRepository(pool), log))
	r := gin.New()
	r.Use(gin.CustomRecoveryWithWriter(nil, func(c *gin.Context, err any) {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"panic": fmt.Sprint(err)})
	}))
	r.Use(func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user) })
	r.POST("/events", h.Create)
	r.PUT("/events/:id", h.Update)
	r.POST("/events/:id/deploy", h.Deploy)
	const legacy = "apisix_plugins"
	plugins := gin.H{"key-auth": gin.H{}}
	path := "/events/" + id.String()
	for _, field := range []string{"plugins", legacy} {
		t.Run("create_"+field, func(t *testing.T) {
			w := credentialsRequest(t, r, "POST", "/events", gin.H{
				"name": field, "slug": field, "kafka_connection_id": conn, "topic_name": "events", field: plugins,
			})
			if w.Code != http.StatusCreated {
				t.Fatalf("create: %d %s", w.Code, w.Body)
			}
			var row struct {
				Data struct {
					Old       json.RawMessage            `json:"apisix_plugins"`
					CreatedBy uuid.UUID                  `json:"created_by"`
					Plugins   map[string]json.RawMessage `json:"plugins"`
				} `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &row); err != nil || row.Data.Old != nil || row.Data.CreatedBy != user || row.Data.Plugins["key-auth"] == nil {
				t.Fatalf("create: %s", w.Body)
			}
		})
	}
	t.Run("deploy", func(t *testing.T) {
		w := credentialsRequest(t, r, "POST", path+"/deploy", gin.H{})
		if w.Code != http.StatusOK {
			t.Fatalf("deploy: %d %s", w.Code, w.Body)
		}
		ea, err := repo.GetByID(ctx, id)
		if err != nil || ea == nil || len(ea.Deployments) != 1 || ea.Deployments[0].EnvironmentID != env ||
			ea.Deployments[0].DeployedBy == nil || *ea.Deployments[0].DeployedBy != user {
			t.Fatalf("deployment: %+v %v", ea, err)
		}
		var ids []string
		if err := json.Unmarshal(ea.Deployments[0].RouteIDs, &ids); err != nil || len(ids) != 1 {
			t.Fatalf("route IDs: %s", ea.Deployments[0].RouteIDs)
		}
		raw, ok, err := configs.Get(ctx, env, "routes", ids[0])
		if err != nil || !ok || !bytes.Contains(raw, []byte(`"key-auth"`)) {
			t.Fatalf("deployed plugin missing: %s %v", raw, err)
		}
		// The key is a reference fuseone-gw resolves, never a value.
		var route struct {
			Plugins struct {
				Rewrite struct {
					Headers struct {
						Set map[string]string `json:"set"`
					} `json:"headers"`
				} `json:"proxy-rewrite"`
			} `json:"plugins"`
		}
		if err := json.Unmarshal(raw, &route); err != nil ||
			route.Plugins.Rewrite.Headers.Set["X-Fuseone-Event-Gateway-Key"] != "$ENV://FUSEONE_EVENT_GATEWAY_KEY" {
			t.Fatalf("deployed route without the Event Gateway key: %s %v", raw, err)
		}
	})
	t.Run("legacy_update", func(t *testing.T) {
		w := credentialsRequest(t, r, "PUT", path, gin.H{legacy: gin.H{"limit-count": gin.H{"count": 5}}})
		ea, err := repo.GetByID(ctx, id)
		if w.Code != http.StatusOK || err != nil || ea == nil || !bytes.Contains(ea.Plugins, []byte(`"limit-count"`)) || bytes.Contains(w.Body.Bytes(), []byte(legacy)) {
			t.Fatalf("update: %d %s %v", w.Code, w.Body, err)
		}
	})
	t.Run("plugins_and_omitted", func(t *testing.T) {
		for _, body := range []gin.H{{"plugins": plugins}, {"description": "metadata edit"}} {
			w := credentialsRequest(t, r, "PUT", path, body)
			ea, err := repo.GetByID(ctx, id)
			if w.Code != http.StatusOK || err != nil || ea == nil || !bytes.Contains(ea.Plugins, []byte(`"key-auth"`)) {
				t.Fatalf("update: %d %s %v", w.Code, w.Body, err)
			}
		}
	})
	t.Run("reject_both", func(t *testing.T) {
		before, err := repo.GetByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		w := credentialsRequest(t, r, "PUT", path, gin.H{"name": "overwritten", legacy: plugins, "plugins": gin.H{}})
		after, err := repo.GetByID(ctx, id)
		if err != nil || w.Code != http.StatusBadRequest || after.Name != before.Name || !bytes.Equal(before.Plugins, after.Plugins) {
			t.Errorf("ambiguous update: %d %s %v", w.Code, w.Body, err)
		}
		w = credentialsRequest(t, r, "POST", "/events", gin.H{"name": "both", "slug": "both", "kafka_connection_id": conn, "topic_name": "events", legacy: plugins, "plugins": gin.H{}})
		if w.Code != http.StatusBadRequest {
			t.Errorf("ambiguous create: %d %s", w.Code, w.Body)
		}
	})
}
