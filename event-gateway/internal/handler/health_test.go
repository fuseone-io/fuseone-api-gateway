// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/event-gateway/internal/model"
	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/stream"
)

type pinger struct {
	err   error
	calls atomic.Int32
	hang  bool
}

func (p *pinger) Ping(ctx context.Context) error {
	p.calls.Add(1)
	if p.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return p.err
}

// pingProvider is a StreamProvider that only answers Ping.
type pingProvider struct {
	stream.StreamProvider
	pinger
}

func (p *pingProvider) Ping(ctx context.Context) error { return p.pinger.Ping(ctx) }

func eventAPI(conn uuid.UUID, p stream.StreamProvider) repository.EventApiWithConnection {
	var api repository.EventApiWithConnection
	api.ID = uuid.New()
	api.Connection = model.StreamConnection{ID: conn, ConnectionType: "kafka"}
	if p != nil {
		api.Provider = p
	}
	return api
}

type readiness struct {
	Status      string `json:"status"`
	Database    string `json:"database"`
	AccessRules string `json:"access_rules"`
	Connections struct {
		Total     int `json:"total"`
		Reachable int `json:"reachable"`
	} `json:"connections"`
}

func ready(t *testing.T, h *Health) (int, readiness) {
	t.Helper()
	w := httptest.NewRecorder()
	h.Ready(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	var body readiness
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: %v", w.Body, err)
	}
	return w.Code, body
}

func TestReadiness(t *testing.T) {
	connA, connB := uuid.New(), uuid.New()
	up := &pingProvider{}
	down := &pingProvider{pinger: pinger{err: errors.New("no broker")}}

	for name, tc := range map[string]struct {
		db        error
		loaded    bool
		apis      []repository.EventApiWithConnection
		want      int
		total     int
		reachable int
	}{
		"no event apis":    {loaded: true, want: http.StatusOK},
		"all reachable":    {loaded: true, apis: []repository.EventApiWithConnection{eventAPI(connA, up), eventAPI(connA, up)}, want: http.StatusOK, total: 1, reachable: 1},
		"one of two down":  {loaded: true, apis: []repository.EventApiWithConnection{eventAPI(connA, up), eventAPI(connB, down)}, want: http.StatusOK, total: 2, reachable: 1},
		"all down":         {loaded: true, apis: []repository.EventApiWithConnection{eventAPI(connB, down)}, want: http.StatusServiceUnavailable, total: 1},
		"provider missing": {loaded: true, apis: []repository.EventApiWithConnection{eventAPI(connB, nil)}, want: http.StatusServiceUnavailable, total: 1},
		"database down":    {db: errors.New("refused"), loaded: true, want: http.StatusServiceUnavailable},
		"rules loading":    {want: http.StatusServiceUnavailable},
	} {
		h := NewHealth(HealthDeps{
			DB:          &pinger{err: tc.db},
			RulesLoaded: func() bool { return tc.loaded },
			EventAPIs:   func() []repository.EventApiWithConnection { return tc.apis },
		})
		code, body := ready(t, h)
		if code != tc.want {
			t.Errorf("%s: %d, want %d (%+v)", name, code, tc.want, body)
		}
		if body.Connections.Total != tc.total || body.Connections.Reachable != tc.reachable {
			t.Errorf("%s: connections %+v, want %d/%d", name, body.Connections, tc.reachable, tc.total)
		}
		if (code == http.StatusOK) != (body.Status == "ready") {
			t.Errorf("%s: status %q with %d", name, body.Status, code)
		}
	}
}

// Probes come often and from several places: one check serves them for a
// moment, and each connection is pinged once per check.
func TestReadinessIsCached(t *testing.T) {
	db := &pinger{}
	p := &pingProvider{}
	conn := uuid.New()
	now := time.Unix(1000, 0)
	h := NewHealth(HealthDeps{
		DB:          db,
		RulesLoaded: func() bool { return true },
		EventAPIs: func() []repository.EventApiWithConnection {
			return []repository.EventApiWithConnection{eventAPI(conn, p), eventAPI(conn, p)}
		},
	})
	h.now = func() time.Time { return now }
	for i := 0; i < 5; i++ {
		ready(t, h)
	}
	if db.calls.Load() != 1 || p.calls.Load() != 1 {
		t.Fatalf("within the cache: db %d, broker %d pings", db.calls.Load(), p.calls.Load())
	}
	now = now.Add(readinessTTL + time.Millisecond)
	ready(t, h)
	if db.calls.Load() != 2 || p.calls.Load() != 2 {
		t.Fatalf("after the cache: db %d, broker %d pings", db.calls.Load(), p.calls.Load())
	}
}

// A broker that does not answer costs the check its timeout, not more.
func TestReadinessBoundsSlowChecks(t *testing.T) {
	h := NewHealth(HealthDeps{
		DB:          &pinger{hang: true},
		RulesLoaded: func() bool { return true },
		EventAPIs: func() []repository.EventApiWithConnection {
			return []repository.EventApiWithConnection{
				eventAPI(uuid.New(), &pingProvider{pinger: pinger{hang: true}}),
				eventAPI(uuid.New(), &pingProvider{pinger: pinger{hang: true}}),
			}
		},
	})
	h.timeout = 50 * time.Millisecond
	start := time.Now()
	code, body := ready(t, h)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("took %s", took)
	}
	if code != http.StatusServiceUnavailable || body.Database != "unreachable" || body.Connections.Reachable != 0 {
		t.Fatalf("%d %+v", code, body)
	}
}

func TestLiveness(t *testing.T) {
	db := &pinger{err: errors.New("down")}
	h := NewHealth(HealthDeps{DB: db, RulesLoaded: func() bool { return false },
		EventAPIs: func() []repository.EventApiWithConnection { return nil }})
	w := httptest.NewRecorder()
	h.Live(w, httptest.NewRequest(http.MethodGet, "/health/live", nil))
	body, _ := io.ReadAll(w.Body)
	if w.Code != http.StatusOK || db.calls.Load() != 0 {
		t.Fatalf("%d %s, db pings %d", w.Code, body, db.calls.Load())
	}
}
