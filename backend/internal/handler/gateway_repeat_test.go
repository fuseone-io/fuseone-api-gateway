// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

func TestGatewayAuditOnlyRecordsActualChangesAndRefusals(t *testing.T) {
	pool, _ := testdb.Pool(t)
	env := testdb.Env(t, pool, "audit")
	reg := service.NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), zap.NewNop())
	reg.SetStore(repository.NewGatewayConfigRepository(pool))
	for _, version := range []string{"console", "v1"} {
		t.Run(version, func(t *testing.T) {
			audit := &fakeAuditor{}
			h := NewAPISIXResourceHandler(reg, audit, "routes")
			if version == "v1" {
				h = h.Versioned(zap.NewNop())
			}
			r := gin.New()
			r.Use(func(c *gin.Context) { c.Set(middleware.EnvironmentIDKey, env) })
			r.PUT("/r/:id", h.Update)
			r.PATCH("/r/:id", h.Patch)
			path := "/r/" + version
			const body = `{"uri":"/a"}`
			for _, step := range []struct {
				method, body string
				count        int
			}{
				{"PUT", body, 1}, {"PUT", body, 1}, {"PATCH", body, 1}, {"PATCH", `{"uri":"/b"}`, 2}, {"PUT", body, 3},
			} {
				if w := call(r, step.method, path, step.body); w.Code != 200 {
					t.Fatal(w.Code)
				}
				if len(audit.actions) != step.count {
					t.Errorf("%s %s: %d audits, want %d", step.method, step.body, len(audit.actions), step.count)
				}
			}
			call(r, "PATCH", path, `[]`)
			if audit.actions[len(audit.actions)-1] != "UPDATE!" {
				t.Error("missing refusal")
			}
		})
	}
}
