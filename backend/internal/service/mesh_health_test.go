// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
)

// The Control API (APISIX's, and the FuseOne Gateway's in its shape) names
// a node by ip; a node down is unhealthy, one mostly healthy still takes
// traffic, and checkers of other upstreams whose id merely starts alike
// do not count.
func TestMeshNodesTakeTheHealthTheControlAPIReports(t *testing.T) {
	body := `[
		{"name":"/apisix/upstreams/1","type":"http","nodes":[
			{"ip":"10.0.0.1","port":80,"hostname":"10.0.0.1","status":"unhealthy"},
			{"ip":"10.0.0.2","port":80,"hostname":"10.0.0.2","status":"mostly_healthy"},
			{"ip":"10.0.0.3","port":80,"hostname":"10.0.0.3","status":"mostly_unhealthy"}]},
		{"name":"/apisix/upstreams/10","type":"http","nodes":[
			{"ip":"10.0.0.4","port":80,"status":"unhealthy"}]}]`
	var checkers []healthChecker
	if err := json.Unmarshal([]byte(body), &checkers); err != nil {
		t.Fatal(err)
	}
	health := map[string][]healthNode{}
	for _, c := range checkers {
		health[c.Name] = c.Nodes
	}
	nodes := []model.ServiceNode{{Host: "10.0.0.1", Port: 80}, {Host: "10.0.0.2", Port: 80},
		{Host: "10.0.0.3", Port: 80}, {Host: "10.0.0.4", Port: 80}}
	(&MeshService{}).applyHealthStatus(nodes, health, apisixUpstream{ID: "1"})
	got := []string{nodes[0].Status, nodes[1].Status, nodes[2].Status, nodes[3].Status}
	want := []string{"unhealthy", "healthy", "unhealthy", ""}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("statuses %q, want %q", got, want)
		}
	}
}

func meshHealthOf(t *testing.T, body string) map[string][]healthNode {
	t.Helper()
	var checkers []healthChecker
	if err := json.Unmarshal([]byte(body), &checkers); err != nil {
		t.Fatal(err)
	}
	health := map[string][]healthNode{}
	for _, c := range checkers {
		health[c.Name] = c.Nodes
	}
	return health
}

// A node checked on another port than it takes traffic on is reported on
// the checks' port.
func TestMeshNodesAreFoundOnTheirHealthCheckPort(t *testing.T) {
	health := meshHealthOf(t, `[{"name":"/apisix/upstreams/1","type":"http","nodes":[
		{"ip":"10.0.0.1","port":9090,"status":"unhealthy"}]}]`)
	nodes := []model.ServiceNode{{Host: "10.0.0.1", Port: 443}}
	u := apisixUpstream{ID: "1", Checks: json.RawMessage(`{"active":{"port":9090,"http_path":"/health"}}`)}
	(&MeshService{}).applyHealthStatus(nodes, health, u)
	if nodes[0].Status != "unhealthy" {
		t.Fatalf("status %q", nodes[0].Status)
	}
}

// A route's or service's inline upstream checker is not the upstream with
// the same id.
func TestMeshNodesTakeOnlyTheirUpstreamsChecker(t *testing.T) {
	health := meshHealthOf(t, `[
		{"name":"/apisix/routes/1","type":"http","nodes":[{"ip":"10.0.0.1","port":80,"status":"unhealthy"}]},
		{"name":"/apisix/services/1","type":"http","nodes":[{"ip":"10.0.0.1","port":80,"status":"unhealthy"}]}]`)
	nodes := []model.ServiceNode{{Host: "10.0.0.1", Port: 80}}
	(&MeshService{}).applyHealthStatus(nodes, health, apisixUpstream{ID: "1"})
	if nodes[0].Status != "" {
		t.Fatalf("status %q, want none", nodes[0].Status)
	}
}

// The mesh shows the environment selected, not the default one.
func TestMeshReadsTheSelectedEnvironment(t *testing.T) {
	def, gw := uuid.New(), uuid.New()
	envs := fakeEnvs{envs: map[uuid.UUID]*model.Environment{
		def: {ID: def, IsDefault: true, Engine: EngineAPISIX, AdminURL: "http://127.0.0.1:1"},
		gw:  {ID: gw, Engine: EngineFuseoneGW},
	}}
	reg := NewAPISIXClientRegistry(envs, &config.APISIXConfig{AdminURL: "http://127.0.0.1:1"}, zap.NewNop())
	store := newMemStore(gw)
	reg.SetRecorder(store)
	ctx := context.Background()
	c, err := reg.GetClient(ctx, gw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateWithID(ctx, "upstreams", "u-gw", json.RawMessage(`{"nodes":{"10.0.0.9:80":1},"type":"roundrobin"}`)); err != nil {
		t.Fatal(err)
	}
	services, err := NewMeshService(reg, zap.NewNop()).ListServices(ctx, gw)
	if err != nil {
		t.Fatal(err)
	}
	if len(services) != 1 || services[0].ID != "u-gw" {
		t.Fatalf("services %+v", services)
	}
}

// The gateway takes ids as strings or numbers: a route, service or upstream
// with numeric ones is still read, and linked.
func TestMeshReadsNumericIDs(t *testing.T) {
	var r apisixRoute
	if err := json.Unmarshal([]byte(`{"id":3,"uri":"/a","upstream_id":7,"service_id":9}`), &r); err != nil {
		t.Fatal(err)
	}
	var svc apisixService
	if err := json.Unmarshal([]byte(`{"id":9,"upstream_id":7}`), &svc); err != nil {
		t.Fatal(err)
	}
	var u apisixUpstream
	if err := json.Unmarshal([]byte(`{"id":7,"nodes":{"10.0.0.1:80":1}}`), &u); err != nil {
		t.Fatal(err)
	}
	if r.ID != "3" || r.UpstreamID != "7" || r.ServiceID != "9" || svc.ID != "9" || svc.UpstreamID != "7" || u.ID != "7" {
		t.Fatalf("route %+v service %+v upstream %+v", r, svc, u)
	}
	byUpstream := (&MeshService{}).buildRoutesByUpstream([]apisixRoute{r}, []apisixService{svc})
	if got := byUpstream["7"]; len(got) != 1 || got[0] != "3" {
		t.Fatalf("routes of upstream 7: %v", got)
	}
}
