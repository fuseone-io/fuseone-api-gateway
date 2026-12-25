// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func metricsSwitchPost(ctx context.Context, r *gin.Engine, url string) int {
	data, _ := json.Marshal(BackendConfig{Type: "prometheus", Prometheus: &PrometheusSettingsPayload{URL: url}})
	req := httptest.NewRequest("POST", "/settings/metrics-backend/switch", bytes.NewReader(data)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}

// The user cancels the request while the candidate Prometheus server is
// being checked, after the handler has saved the proposed settings.
func TestACancelledSwitchStoresNothing(t *testing.T) {
	for _, prior := range []bool{false, true} {
		name := "first"
		if prior {
			name = "replacement"
		}
		t.Run(name, func(t *testing.T) {
			h, repo, r, _ := credentialsHandler(t)
			ctx := context.Background()
			if prior {
				up := promUp()
				defer up.Close()
				if code := metricsSwitchPost(ctx, r, up.URL); code != 200 {
					t.Fatalf("initial switch: %d", code)
				}
			}
			before, err := repo.Get(ctx, "analytics_backend")
			if err != nil {
				t.Fatal(err)
			}
			was := h.proxy.CurrentMetricsType()
			reqCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			candidate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				cancel()
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer candidate.Close()
			code := metricsSwitchPost(reqCtx, r, candidate.URL)
			if code == 200 || reqCtx.Err() == nil {
				t.Fatalf("expected cancellation and failure, got status %d", code)
			}
			if h.proxy.CurrentMetricsType() != was {
				t.Error("runtime backend changed despite failed switch")
			}
			after, err := repo.Get(ctx, "analytics_backend")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Errorf("after cancellation the database changed; failed candidate still present: %t", bytes.Contains(after, []byte(candidate.URL)))
			}
		})
	}
}

// A delayed rejection on one API instance must not undo a successful
// switch committed by a second API instance against the same database.
func TestAFailedSwitchKeepsAnotherInstancesSwitch(t *testing.T) {
	h, repo, r, user := credentialsHandler(t)
	otherHandler := NewAnalyticsBackendHandler(repository.NewAnalyticsProxy(nil, zap.NewNop()), repo, h.auditor, zap.NewNop())
	other := gin.New()
	other.Use(func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user) })
	other.POST("/settings/metrics-backend/switch", otherHandler.SwitchMetricsBackend)
	started, release := make(chan struct{}), make(chan struct{})
	var start, finish sync.Once
	unblock := func() { finish.Do(func() { close(release) }) }
	candidate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		start.Do(func() { close(started) })
		<-release
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer candidate.Close()
	defer unblock()
	good := promUp()
	defer good.Close()
	ctx := context.Background()
	failed := make(chan int, 1)
	go func() { failed <- metricsSwitchPost(ctx, r, candidate.URL) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not reach candidate")
	}
	// Permit implementations with a shared lock to serialize the switches.
	timer := time.AfterFunc(2*time.Second, unblock)
	defer timer.Stop()
	code := metricsSwitchPost(ctx, other, good.URL)
	unblock()
	if first := <-failed; first == 200 {
		t.Fatal("expected first switch to fail")
	}
	if code != 200 {
		t.Fatalf("second switch: %d", code)
	}
	after, err := repo.Get(ctx, "analytics_backend")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(after, []byte(good.URL)) {
		t.Errorf("successful settings lost after another instance rolled back; row missing: %t", after == nil)
	}
}

// A switch that connects after another instance stored its own is a
// conflict: it neither overwrites it nor goes in use.
func TestASwitchOverAnotherInstancesIsAConflict(t *testing.T) {
	h, repo, r, user := credentialsHandler(t)
	otherHandler := NewAnalyticsBackendHandler(repository.NewAnalyticsProxy(nil, zap.NewNop()), repo, h.auditor, zap.NewNop())
	other := gin.New()
	other.Use(func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user) })
	other.POST("/settings/metrics-backend/switch", otherHandler.SwitchMetricsBackend)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(started) })
		<-release
		w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	defer slow.Close()
	good := promUp()
	defer good.Close()
	ctx := context.Background()
	first := make(chan int, 1)
	go func() { first <- metricsSwitchPost(ctx, r, slow.URL) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not reach its backend")
	}
	if code := metricsSwitchPost(ctx, other, good.URL); code != 200 {
		t.Fatalf("other instance: %d", code)
	}
	close(release)
	if code := <-first; code != http.StatusConflict {
		t.Errorf("a switch over another instance's: %d, want 409", code)
	}
	after, _ := repo.Get(ctx, "analytics_backend")
	if !bytes.Contains(after, []byte(good.URL)) || bytes.Contains(after, []byte(slow.URL)) {
		t.Errorf("stored: %s", after)
	}
	if h.proxy.CurrentMetricsType() != repository.BackendPostgreSQL {
		t.Errorf("the refused switch went in use: %s", h.proxy.CurrentMetricsType())
	}
}
