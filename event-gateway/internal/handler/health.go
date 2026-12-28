// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/stream"
)

const (
	// readinessTTL is how long one check answers the probes.
	readinessTTL = 5 * time.Second
	// readinessTimeout bounds each ping of a check.
	readinessTimeout = 2 * time.Second
)

// Pinger is what the readiness check asks of PostgreSQL.
type Pinger interface {
	Ping(ctx context.Context) error
}

// HealthDeps are what the readiness check looks at.
type HealthDeps struct {
	DB          Pinger
	RulesLoaded func() bool
	EventAPIs   func() []repository.EventApiWithConnection
}

// Health serves the liveness and readiness probes.
type Health struct {
	deps    HealthDeps
	timeout time.Duration
	now     func() time.Time

	mu   sync.Mutex
	at   time.Time
	last readinessReport
}

func NewHealth(deps HealthDeps) *Health {
	return &Health{deps: deps, timeout: readinessTimeout, now: time.Now}
}

type readinessReport struct {
	Status      string `json:"status"`
	Database    string `json:"database"`
	AccessRules string `json:"access_rules"`
	Connections struct {
		Total     int `json:"total"`
		Reachable int `json:"reachable"`
	} `json:"connections"`
	ready bool
}

// Live answers while the process serves HTTP; it checks nothing else, so
// an outage of PostgreSQL or of a broker never restarts the pod.
func (h *Health) Live(w http.ResponseWriter, r *http.Request) {
	writeHealth(w, http.StatusOK, map[string]string{"status": "ok"})
}

// Ready answers 200 when the Event Gateway can serve: PostgreSQL answers,
// the access rules are loaded, and at least one broker connection in use
// is reachable (or none is in use). One connection down out of several
// leaves it ready, so a single broker does not take every Event API out of
// service; the report counts the reachable connections.
func (h *Health) Ready(w http.ResponseWriter, r *http.Request) {
	rep := h.check()
	status := http.StatusOK
	if !rep.ready {
		status = http.StatusServiceUnavailable
	}
	writeHealth(w, status, rep)
}

// check runs one readiness check, or reuses the last one while it is
// fresh. Concurrent probes wait for the check in progress.
func (h *Health) check() readinessReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	if now := h.now(); !h.at.IsZero() && now.Sub(h.at) < readinessTTL {
		return h.last
	}
	// Not the probe's context: the result serves other probes too.
	ctx, cancel := context.WithTimeout(context.Background(), h.timeout)
	defer cancel()

	var rep readinessReport
	dbErr := make(chan error, 1)
	go func() { dbErr <- h.deps.DB.Ping(ctx) }()
	rep.Connections.Total, rep.Connections.Reachable = pingConnections(ctx, h.deps.EventAPIs())

	rep.Database = "ok"
	if <-dbErr != nil {
		rep.Database = "unreachable"
	}
	rep.AccessRules = "loaded"
	if !h.deps.RulesLoaded() {
		rep.AccessRules = "loading"
	}
	rep.ready = rep.Database == "ok" && rep.AccessRules == "loaded" &&
		(rep.Connections.Total == 0 || rep.Connections.Reachable > 0)
	rep.Status = "ready"
	if !rep.ready {
		rep.Status = "not_ready"
	}
	h.at, h.last = h.now(), rep
	return rep
}

// pingConnections pings each connection the Event APIs use once, all at
// the same time. A connection without a provider could not be opened.
func pingConnections(ctx context.Context, apis []repository.EventApiWithConnection) (total, reachable int) {
	providers := make(map[uuid.UUID]stream.StreamProvider)
	for _, api := range apis {
		if p, seen := providers[api.Connection.ID]; !seen || p == nil {
			providers[api.Connection.ID] = api.Provider
		}
	}
	results := make(chan bool, len(providers))
	for _, p := range providers {
		go func(p stream.StreamProvider) {
			results <- p != nil && p.Ping(ctx) == nil
		}(p)
	}
	for range providers {
		if <-results {
			reachable++
		}
	}
	return len(providers), reachable
}

func writeHealth(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
