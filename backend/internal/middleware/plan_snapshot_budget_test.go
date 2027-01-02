// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/fuseone/api-gateway/internal/repository"
)

// A handler that tells only a failure of a write the plans budget refused
// answers the refusal; anything else passes as it is.
func TestAWriteThePlansBudgetRefusedIsAnsweredAsSuch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	refusal := &pgconn.PgError{Code: "23514", ConstraintName: "plan_snapshot_budget"}
	other := &pgconn.PgError{Code: "23514", ConstraintName: "plans_open"}
	r := gin.New()
	r.Use(PlanSnapshotBudget())
	commit := func(c *gin.Context, err error) {
		repository.SnapshotRefusalTracer{}.TraceQueryEnd(c.Request.Context(), nil, pgx.TraceQueryEndData{Err: err})
	}
	r.POST("/refused", func(c *gin.Context) {
		commit(c, refusal)
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "failed: " + refusal.Error()}})
	})
	r.POST("/told", func(c *gin.Context) {
		commit(c, refusal)
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "bad"}})
	})
	r.POST("/failed", func(c *gin.Context) {
		commit(c, other)
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "failed"}})
	})
	for path, want := range map[string]struct {
		status int
		code   string
	}{
		"/refused": {http.StatusConflict, repository.PlanSnapshotTooLargeCode},
		"/told":    {http.StatusBadRequest, ""},
		"/failed":  {http.StatusInternalServerError, ""},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		var body struct {
			Error struct{ Code, Message string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %s", path, w.Body)
		}
		if w.Code != want.status || body.Error.Code != want.code {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}
