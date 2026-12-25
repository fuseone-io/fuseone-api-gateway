// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

func hnode(host string, port int, status string) repository.HealthNode {
	return repository.HealthNode{Host: host, Port: port, Status: status}
}

// The nodes of each checker as APISIX's Control API shows them, their
// health combined over the data planes that report it, and stale reports
// left out.
func TestUpstreamHealthCombinesTheDataPlanes(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	u1 := func(nodes ...repository.HealthNode) []repository.HealthChecker {
		return []repository.HealthChecker{{Owner: "upstreams/u1", Type: "http", Nodes: nodes}}
	}
	reports := []repository.DataPlaneHealth{
		{Name: "edge-2", ReportedAt: now.Add(-5 * time.Second), Checkers: append(u1(
			repository.HealthNode{Host: "10.0.0.1", Port: 80, Status: "unhealthy", TCPFailure: 2},
			hnode("10.0.0.2", 80, "healthy"),
			hnode("10.0.0.3", 80, "unhealthy"),
		), repository.HealthChecker{Owner: "routes/r1", Type: "tcp",
			Nodes: []repository.HealthNode{hnode("api.test", 443, "mostly_healthy")}})},
		{Name: "edge-1", ReportedAt: now.Add(-time.Second), Checkers: u1(
			repository.HealthNode{Host: "10.0.0.1", Port: 80, Status: "healthy", Success: 1},
			hnode("10.0.0.2", 80, "healthy"),
			hnode("10.0.0.3", 80, "unhealthy"),
		)},
		// stopped reporting: left out
		{Name: "edge-9", ReportedAt: now.Add(-HealthStaleAfter - time.Second), Checkers: u1(
			hnode("10.0.0.2", 80, "unhealthy"),
		)},
	}
	got := UpstreamHealth(reports, now)
	want := []HealthCheckerView{
		{Name: "/apisix/routes/r1", Type: "tcp", Nodes: []HealthNodeView{
			{IP: "api.test", Port: 443, Hostname: "api.test", Status: "mostly_healthy",
				DataPlanes: []NodeOnDataPlane{{Name: "edge-2", Status: "mostly_healthy"}}},
		}},
		{Name: "/apisix/upstreams/u1", Type: "http", Nodes: []HealthNodeView{
			{IP: "10.0.0.1", Port: 80, Hostname: "10.0.0.1", Status: "mostly_healthy",
				Counter:    HealthCounter{Success: 1, TCPFailure: 2},
				DataPlanes: []NodeOnDataPlane{{Name: "edge-1", Status: "healthy"}, {Name: "edge-2", Status: "unhealthy"}}},
			{IP: "10.0.0.2", Port: 80, Hostname: "10.0.0.2", Status: "healthy",
				DataPlanes: []NodeOnDataPlane{{Name: "edge-1", Status: "healthy"}, {Name: "edge-2", Status: "healthy"}}},
			{IP: "10.0.0.3", Port: 80, Hostname: "10.0.0.3", Status: "unhealthy",
				DataPlanes: []NodeOnDataPlane{{Name: "edge-1", Status: "unhealthy"}, {Name: "edge-2", Status: "unhealthy"}}},
		}},
	}
	if !reflect.DeepEqual(got, want) {
		a, _ := json.MarshalIndent(got, "", " ")
		t.Fatalf("got %s", a)
	}
	if got := UpstreamHealth(nil, now); got == nil || len(got) != 0 {
		t.Fatalf("no reports: %#v", got)
	}
}

// Fewer usable than not, across data planes, reads mostly unhealthy.
func TestUpstreamHealthMostlyUnhealthyWhenFewerTakeTraffic(t *testing.T) {
	now := time.Now()
	r := func(name, status string) repository.DataPlaneHealth {
		return repository.DataPlaneHealth{Name: name, ReportedAt: now, Checkers: []repository.HealthChecker{
			{Owner: "upstreams/u", Type: "http", Nodes: []repository.HealthNode{hnode("n", 1, status)}}}}
	}
	got := UpstreamHealth([]repository.DataPlaneHealth{r("a", "healthy"), r("b", "unhealthy"), r("c", "mostly_unhealthy")}, now)
	if s := got[0].Nodes[0].Status; s != "mostly_unhealthy" {
		t.Fatalf("status %s", s)
	}
}

type healthOf map[uuid.UUID][]repository.DataPlaneHealth

func (h healthOf) Health(_ context.Context, env uuid.UUID) ([]repository.DataPlaneHealth, error) {
	return h[env], nil
}

// On the FuseOne Gateway the Control API's health check comes from the
// environment's data planes; without a source, it is an error.
func TestUpstreamHealthOfAnEnvironmentOnTheGateway(t *testing.T) {
	env := uuid.New()
	client := NewStoreAdminClient(nil, env, nil, nil)
	if _, err := client.GetUpstreamHealth(context.Background()); err == nil {
		t.Fatal("health without a source")
	}
	client.store.health = healthOf{env: {{Name: "edge-1", ReportedAt: time.Now(), Checkers: []repository.HealthChecker{
		{Owner: "upstreams/u1", Type: "http", Nodes: []repository.HealthNode{hnode("10.0.0.1", 80, "healthy")}}}}}}
	body, err := client.GetUpstreamHealth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal(body, &got); err != nil || len(got) != 1 || got[0]["name"] != "/apisix/upstreams/u1" {
		t.Fatalf("got %s %v", body, err)
	}
}

// The registry hands its health source to the store clients it makes, the
// default environment's fallback included.
func TestRegistryStoreClientsAnswerUpstreamHealth(t *testing.T) {
	gw := uuid.New()
	envs := fakeEnvs{envs: map[uuid.UUID]*model.Environment{gw: {ID: gw, IsDefault: true, Engine: EngineFuseoneGW}}}
	reg := NewAPISIXClientRegistry(envs, &config.APISIXConfig{}, zap.NewNop())
	reg.SetRecorder(newMemStore(gw))
	reg.SetHealth(healthOf{gw: {{Name: "edge-1", ReportedAt: time.Now(), Checkers: []repository.HealthChecker{
		{Owner: "upstreams/u1", Type: "http", Nodes: []repository.HealthNode{hnode("10.0.0.1", 80, "unhealthy")}}}}}})
	ctx := context.Background()
	c, err := reg.GetClient(ctx, gw)
	if err != nil {
		t.Fatal(err)
	}
	for _, client := range []*APISIXClient{c, reg.Fallback()} {
		body, err := client.GetUpstreamHealth(ctx)
		if err != nil || !json.Valid(body) || !strings.Contains(string(body), `"status":"unhealthy"`) {
			t.Fatalf("got %s %v", body, err)
		}
	}
}
