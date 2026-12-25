// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"testing"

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
	(&MeshService{}).applyHealthStatus(nodes, health, "1")
	got := []string{nodes[0].Status, nodes[1].Status, nodes[2].Status, nodes[3].Status}
	want := []string{"unhealthy", "healthy", "unhealthy", ""}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("statuses %q, want %q", got, want)
		}
	}
}
