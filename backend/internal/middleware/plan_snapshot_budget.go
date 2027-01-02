// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"encoding/json"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// PlanSnapshotBudget answers any write the plans budget refused with the
// refusal itself (409, PLAN_SNAPSHOT_TOO_LARGE), where the handler could
// only tell a failure (5xx). The database's refusal is seen on the
// request's context (repository.SnapshotRefusalTracer on the pool).
func PlanSnapshotBudget() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead {
			c.Next()
			return
		}
		ctx := repository.WithSnapshotRefusals(c.Request.Context())
		c.Request = c.Request.WithContext(ctx)
		c.Writer = &budgetWriter{ResponseWriter: c.Writer, refused: func() bool { return repository.SnapshotRefused(ctx) }}
		c.Next()
	}
}

// budgetWriter replaces a failure answered after a refusal by the budget.
type budgetWriter struct {
	gin.ResponseWriter
	refused  func() bool
	replaced bool
	wrote    bool
}

func (w *budgetWriter) WriteHeader(code int) {
	if code >= http.StatusInternalServerError && !w.ResponseWriter.Written() && w.refused() {
		w.replaced = true
		code = http.StatusConflict
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *budgetWriter) Write(b []byte) (int, error) {
	if !w.replaced {
		return w.ResponseWriter.Write(b)
	}
	if !w.wrote {
		w.wrote = true
		body, _ := json.Marshal(model.NewErrorResponse(repository.PlanSnapshotTooLargeCode,
			repository.ErrPlanSnapshotTooLarge.Error()))
		w.ResponseWriter.Header().Set("Content-Type", "application/json; charset=utf-8")
		if _, err := w.ResponseWriter.Write(body); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

func (w *budgetWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }
