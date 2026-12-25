// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
)

// HealthStaleAfter is how old a data plane's health report may be: they
// come every 30 s at least, so an older one is of a data plane that stopped
// (or cannot reach the control plane), and is left out.
const HealthStaleAfter = 90 * time.Second

// HealthSource is where the upstream health of an environment on fuseone-gw
// comes from: its data planes' reports (repository.DataPlaneRepository).
type HealthSource interface {
	Health(ctx context.Context, env uuid.UUID) ([]repository.DataPlaneHealth, error)
}

// HealthCheckerView is a checker as APISIX's Control API shows it at
// /v1/healthcheck, so the console reads both alike.
type HealthCheckerView struct {
	Name  string           `json:"name"`
	Type  string           `json:"type"`
	Nodes []HealthNodeView `json:"nodes"`
}

// HealthNodeView is a node, its health combined over the data planes, each
// of which is listed with what it sees.
type HealthNodeView struct {
	IP         string            `json:"ip"`
	Port       int               `json:"port"`
	Hostname   string            `json:"hostname"`
	Status     string            `json:"status"`
	Counter    HealthCounter     `json:"counter"`
	DataPlanes []NodeOnDataPlane `json:"data_planes"`
}

// HealthCounter sums the data planes' counts toward the next change.
type HealthCounter struct {
	Success        int `json:"success"`
	HTTPFailure    int `json:"http_failure"`
	TCPFailure     int `json:"tcp_failure"`
	TimeoutFailure int `json:"timeout_failure"`
}

// NodeOnDataPlane is a node's health as one data plane finds it.
type NodeOnDataPlane struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// UpstreamHealth combines the data planes' reports, those newer than
// HealthStaleAfter, into checkers by name and nodes by host and port. A
// node every data plane agrees on has that health; otherwise it is mostly
// healthy when at least half of them send it traffic (healthy or mostly
// healthy), else mostly unhealthy.
func UpstreamHealth(reports []repository.DataPlaneHealth, now time.Time) []HealthCheckerView {
	type key struct {
		host string
		port int
	}
	type checker struct {
		view  HealthCheckerView
		nodes map[key]*HealthNodeView
	}
	byName := map[string]*checker{}
	for _, r := range reports {
		if now.Sub(r.ReportedAt) > HealthStaleAfter {
			continue
		}
		for _, c := range r.Checkers {
			name := "/apisix/" + c.Owner
			ch := byName[name]
			if ch == nil {
				ch = &checker{view: HealthCheckerView{Name: name, Type: c.Type}, nodes: map[key]*HealthNodeView{}}
				byName[name] = ch
			}
			for _, n := range c.Nodes {
				k := key{n.Host, n.Port}
				v := ch.nodes[k]
				if v == nil {
					v = &HealthNodeView{IP: n.Host, Port: n.Port, Hostname: n.Host}
					ch.nodes[k] = v
				}
				v.Counter.Success += n.Success
				v.Counter.HTTPFailure += n.HTTPFailure
				v.Counter.TCPFailure += n.TCPFailure
				v.Counter.TimeoutFailure += n.TimeoutFailure
				v.DataPlanes = append(v.DataPlanes, NodeOnDataPlane{Name: r.Name, Status: n.Status})
			}
		}
	}
	out := make([]HealthCheckerView, 0, len(byName))
	for _, ch := range byName {
		nodes := make([]HealthNodeView, 0, len(ch.nodes))
		for _, v := range ch.nodes {
			slices.SortFunc(v.DataPlanes, func(a, b NodeOnDataPlane) int { return cmp.Compare(a.Name, b.Name) })
			v.Status = combinedHealth(v.DataPlanes)
			nodes = append(nodes, *v)
		}
		slices.SortFunc(nodes, func(a, b HealthNodeView) int {
			return cmp.Or(cmp.Compare(a.IP, b.IP), cmp.Compare(a.Port, b.Port))
		})
		ch.view.Nodes = nodes
		out = append(out, ch.view)
	}
	slices.SortFunc(out, func(a, b HealthCheckerView) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

func combinedHealth(on []NodeOnDataPlane) string {
	usable := 0
	same := true
	for _, d := range on {
		same = same && d.Status == on[0].Status
		if d.Status == "healthy" || d.Status == "mostly_healthy" {
			usable++
		}
	}
	switch {
	case same:
		return on[0].Status
	case usable*2 >= len(on):
		return "mostly_healthy"
	default:
		return "mostly_unhealthy"
	}
}

// upstreamHealth is the Control API's /v1/healthcheck of the environment,
// from its data planes.
func (a *storeAdmin) upstreamHealth(ctx context.Context) (json.RawMessage, error) {
	if a.health == nil {
		return nil, errors.New("no upstream health on this control plane")
	}
	reports, err := a.health.Health(ctx, a.env)
	if err != nil {
		return nil, err
	}
	return json.Marshal(UpstreamHealth(reports, a.now()))
}
