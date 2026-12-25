// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

type planesOf map[uuid.UUID][]repository.DataPlane

func (p planesOf) List(_ context.Context, env uuid.UUID) ([]repository.DataPlane, error) {
	return p[env], nil
}

// On the FuseOne Gateway the gateway is as healthy as its data planes:
// none serving a revision is unhealthy; some offline or not serving, one
// refusing a revision or serving one only in part, degraded.
func TestGatewayStatusOfAnEnvironmentOnTheGateway(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { t := now.Add(-d); return &t }
	valid := now.Add(time.Hour)
	served := int64(5)
	online := repository.DataPlane{Name: "a", CertExpiresAt: valid, LastSeenAt: ago(time.Minute), AppliedRevision: &served}
	zero := int64(0)
	notServing := online
	notServing.AppliedRevision = &zero
	notReporting := online
	notReporting.AppliedRevision = nil
	partial := online
	partial.ApplyErrors = []string{"routes/r1: unknown plugin"}
	offline := repository.DataPlane{Name: "b", CertExpiresAt: valid, LastSeenAt: ago(DataPlaneOnlineWithin + time.Second)}
	never := repository.DataPlane{Name: "c", CertExpiresAt: valid}
	revoked := offline
	revoked.RevokedAt = ago(time.Hour)
	expired := offline
	expired.CertExpiresAt = now.Add(-time.Minute)
	refusing := online
	refusing.RefusedRevision = 7
	for _, c := range []struct {
		name   string
		planes []repository.DataPlane
		want   string
	}{
		{"none", nil, "unhealthy"},
		{"all online", []repository.DataPlane{online, online}, "healthy"},
		{"revoked and expired ones do not count", []repository.DataPlane{online, revoked, expired}, "healthy"},
		{"one offline", []repository.DataPlane{online, offline}, "degraded"},
		{"one never connected", []repository.DataPlane{online, never}, "degraded"},
		{"one refusing a revision", []repository.DataPlane{online, refusing}, "degraded"},
		{"none online", []repository.DataPlane{offline, never}, "unhealthy"},
		{"online but serving nothing", []repository.DataPlane{notServing}, "unhealthy"},
		{"online but not telling what it serves", []repository.DataPlane{notReporting}, "unhealthy"},
		{"one online serving nothing yet", []repository.DataPlane{online, notServing}, "degraded"},
		{"one serving a revision in part", []repository.DataPlane{online, partial}, "degraded"},
		{"the only one serving in part", []repository.DataPlane{partial}, "degraded"},
		{"the only one refusing while it serves the previous one", []repository.DataPlane{refusing}, "degraded"},
	} {
		env := uuid.New()
		client := NewStoreAdminClient(nil, env, nil, nil)
		client.store.planes = planesOf{env: c.planes}
		client.store.now = func() time.Time { return now }
		if got := client.GatewayStatus(context.Background()); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	// without a source there is nothing to tell it by
	if got := NewStoreAdminClient(nil, uuid.New(), nil, nil).GatewayStatus(context.Background()); got != "unhealthy" {
		t.Errorf("no source: %s", got)
	}
}

// On APISIX it is whether its Admin API answers.
func TestGatewayStatusOfAnEnvironmentOnAPISIX(t *testing.T) {
	code := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"total":0,"list":[]}`))
	}))
	defer srv.Close()
	client := NewAPISIXClient(&config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop())
	if got := client.GatewayStatus(context.Background()); got != "healthy" {
		t.Fatalf("answering: %s", got)
	}
	code = http.StatusInternalServerError
	if got := client.GatewayStatus(context.Background()); got != "unhealthy" {
		t.Fatalf("failing: %s", got)
	}
}

// The registry hands its data plane source to the store clients, the
// default environment's fallback included.
func TestRegistryStoreClientsTellTheGatewayStatus(t *testing.T) {
	gw := uuid.New()
	envs := fakeEnvs{envs: map[uuid.UUID]*model.Environment{gw: {ID: gw, IsDefault: true, Engine: EngineFuseoneGW}}}
	reg := NewAPISIXClientRegistry(envs, &config.APISIXConfig{}, zap.NewNop())
	reg.SetRecorder(newMemStore(gw))
	seen, served := time.Now(), int64(1)
	reg.SetDataPlanes(planesOf{gw: {{Name: "a", CertExpiresAt: seen.Add(time.Hour), LastSeenAt: &seen, AppliedRevision: &served}}})
	ctx := context.Background()
	c, err := reg.GetClient(ctx, gw)
	if err != nil {
		t.Fatal(err)
	}
	for _, client := range []*APISIXClient{c, reg.Fallback()} {
		if got := client.GatewayStatus(ctx); got != "healthy" {
			t.Fatalf("got %s", got)
		}
	}
}
