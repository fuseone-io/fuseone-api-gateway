// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// countedProm is a Prometheus answering every query, counting them.
func countedProm(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// replica is a second instance of the API over the same database.
func replica(t *testing.T, repo *repository.SettingsRepository, audit *middleware.AuditLogger, user uuid.UUID) (*AnalyticsBackendHandler, *gin.Engine) {
	t.Helper()
	h := NewAnalyticsBackendHandler(repository.NewAnalyticsProxy(nil, zap.NewNop()), repo, audit, zap.NewNop())
	h.SetSealer(sealing.New("test-only"))
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(string(middleware.UserIDKey), user) })
	r.POST("/settings/metrics-backend/switch", h.SwitchMetricsBackend)
	return h, r
}

func TestAnotherInstancesSwitchIsFollowed(t *testing.T) {
	ctx := context.Background()
	a, repo, _, user := credentialsHandler(t)
	b, rb := replica(t, repo, a.auditor, user)
	prom, hits := countedProm(t)

	if code := metricsSwitchPost(ctx, rb, prom.URL); code != 200 {
		t.Fatalf("switch on the other instance: %d", code)
	}
	if b.proxy.CurrentMetricsType() != repository.BackendPrometheus {
		t.Fatal("the other instance did not switch")
	}
	a.Reconcile(ctx)
	if a.proxy.CurrentMetricsType() != repository.BackendPrometheus {
		t.Fatalf("not followed: %s", a.proxy.CurrentMetricsType())
	}
	// nothing changed since: nothing is connected again
	before := hits.Load()
	a.Reconcile(ctx)
	b.Reconcile(ctx)
	if n := hits.Load(); n != before {
		t.Errorf("%d connection(s) again with nothing changed", n-before)
	}
}

func TestABackendThatCannotBeConnectedKeepsTheOneInUse(t *testing.T) {
	ctx := context.Background()
	a, repo, r, user := credentialsHandler(t)
	prom, _ := countedProm(t)
	if code := metricsSwitchPost(ctx, r, prom.URL); code != 200 {
		t.Fatalf("switch: %d", code)
	}
	store := func(url string) {
		t.Helper()
		raw, _ := json.Marshal(AnalyticsBackendSettings{
			TraceBackend:   &BackendConfig{Type: "postgresql"},
			MetricsBackend: &BackendConfig{Type: "prometheus", Prometheus: &PrometheusSettingsPayload{URL: url}},
		})
		if err := repo.Upsert(ctx, "analytics_backend", raw, user); err != nil {
			t.Fatal(err)
		}
	}
	down := promUp()
	down.Close()
	store(down.URL)
	a.Reconcile(ctx)
	if a.proxy.CurrentMetricsType() != repository.BackendPrometheus {
		t.Fatalf("the backend in use was dropped: %s", a.proxy.CurrentMetricsType())
	}
	// it is tried again: once it answers, it is in use
	next, hits := countedProm(t)
	store(next.URL)
	a.Reconcile(ctx)
	if hits.Load() == 0 {
		t.Error("the stored backend was not tried again")
	}
}

func TestAnOwnSwitchIsNotConnectedAgain(t *testing.T) {
	ctx := context.Background()
	a, _, r, _ := credentialsHandler(t)
	prom, hits := countedProm(t)
	if code := metricsSwitchPost(ctx, r, prom.URL); code != 200 {
		t.Fatalf("switch: %d", code)
	}
	before := hits.Load()
	a.Reconcile(ctx)
	if n := hits.Load(); n != before {
		t.Errorf("its own switch connected again (%d)", n-before)
	}
}

func TestSettingsRemovedAreFollowed(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	repo := repository.NewSettingsRepository(pool)
	var user uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	a, r := replica(t, repo, middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop()), user)
	prom, _ := countedProm(t)
	if code := metricsSwitchPost(ctx, r, prom.URL); code != 200 {
		t.Fatalf("switch: %d", code)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM system_settings WHERE key = 'analytics_backend'"); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(ctx)
	if a.proxy.CurrentMetricsType() != repository.BackendPostgreSQL {
		t.Errorf("metrics %s with no settings", a.proxy.CurrentMetricsType())
	}
}

// Two instances, one following the settings: the other's switch reaches
// it by notification, and a write that sends none by the periodic
// reconciliation.
func TestASwitchReachesTheOtherInstances(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool, dsn := testdb.Pool(t)
	repo := repository.NewSettingsRepository(pool)
	var user uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users LIMIT 1").Scan(&user); err != nil {
		t.Fatal(err)
	}
	audit := middleware.NewAuditLogger(repository.NewAuditRepository(pool), zap.NewNop())
	a, _ := replica(t, repo, audit, user)
	_, rb := replica(t, repo, audit, user)
	ready := make(chan struct{})
	go service.FollowSettings(ctx, dsn, map[string]func(context.Context){"analytics_backend": a.Reconcile}, 2*time.Second, zap.NewNop(), ready)
	<-ready
	within := func(d time.Duration, want repository.AnalyticsBackendType, why string) {
		t.Helper()
		deadline := time.Now().Add(d)
		for a.proxy.CurrentMetricsType() != want {
			if time.Now().After(deadline) {
				t.Fatalf("%s: metrics %s, want %s", why, a.proxy.CurrentMetricsType(), want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	prom, _ := countedProm(t)
	if code := metricsSwitchPost(ctx, rb, prom.URL); code != 200 {
		t.Fatalf("switch on the other instance: %d", code)
	}
	within(time.Second, repository.BackendPrometheus, "notified")

	// a write that sends no notification (one lost)
	if _, err := pool.Exec(ctx, `UPDATE system_settings SET value = '{"trace_backend":{"type":"postgresql"},"metrics_backend":{"type":"postgresql"}}' WHERE key = 'analytics_backend'`); err != nil {
		t.Fatal(err)
	}
	within(5*time.Second, repository.BackendPostgreSQL, "reconciled")
}
