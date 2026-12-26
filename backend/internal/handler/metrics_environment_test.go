// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
)

// Every metrics query reads the environments the request's environment
// covers.
func TestMetricsQueriesAreOfTheRequestsEnvironment(t *testing.T) {
	env := uuid.New()
	var asked uuid.UUID
	mock := &mockMetricsQuerier{summaryResult: &model.MetricsSummary{}}
	h := NewMetricsHandler(mock)
	h.UseEnvironments(func(_ context.Context, id uuid.UUID) ([]uuid.UUID, error) {
		asked = id
		return []uuid.UUID{id, uuid.Nil}, nil
	})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.EnvironmentContext())
	r.GET("/s", h.Summary)
	r.GET("/t", h.TimeSeries)
	r.GET("/r", h.TopRoutes)
	r.GET("/c", h.TopConsumers)
	for _, path := range []string{"/s", "/t", "/r", "/c"} {
		mock.lastFilter.Environments = nil
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path+"?range=1h", nil)
		req.Header.Set("X-Environment-ID", env.String())
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		if asked != env || !slices.Equal(mock.lastFilter.Environments, []uuid.UUID{env, uuid.Nil}) {
			t.Errorf("%s: asked %s, filter %v", path, asked, mock.lastFilter.Environments)
		}
	}
}

func TestMetricsQueriesFailWhenTheEnvironmentCannotBeRead(t *testing.T) {
	h := NewMetricsHandler(&mockMetricsQuerier{summaryResult: &model.MetricsSummary{}})
	h.UseEnvironments(func(context.Context, uuid.UUID) ([]uuid.UUID, error) { return nil, errors.New("db down") })
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/s", h.Summary)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/s", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("got %d %s, want 500", w.Code, w.Body)
	}
}
