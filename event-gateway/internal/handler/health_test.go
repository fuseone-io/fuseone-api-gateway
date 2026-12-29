// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/service"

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

// A failed initial dial must not turn an active connection into an empty
// deployment. Exercise the actual repository and config manager, not just
// a hand-built slice of providers.
func TestReadinessWithUnavailableNATSAtStartup(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1 // Use the same session for all temporary tables.
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "nats://" + ln.Addr().String()
	ln.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	id := uuid.New()
	exec(`CREATE TEMP TABLE kafka_connections AS SELECT
        gen_random_uuid() AS id, 'nats' AS connection_type, '{}'::text[] AS brokers,
        '' AS security_protocol, NULL::text AS sasl_mechanism, NULL::text AS sasl_username,
        NULL::text AS sasl_password, ARRAY[$1::text] AS nats_urls, NULL::text AS nats_token,
        NULL::text AS nats_nkey_seed, NULL::text AS nats_credentials, false AS nats_jetstream,
        false AS nats_tls, NULL::jsonb AS nats_stream, true AS is_active, NULL::text AS tls_ca_cert,
        NULL::text AS tls_client_cert, NULL::text AS tls_client_key`, url)
	exec(`CREATE TEMP TABLE event_apis AS SELECT
        $1::uuid AS id, 'orders' AS name, '' AS description, 'orders' AS slug,
        id AS kafka_connection_id, 'orders' AS topic_name, true AS rest_produce,
        false AS rest_consume, false AS sse_enabled, false AS websocket_enabled,
        true AS webhook_enabled, false AS websocket_publish, '{}'::text[] AS websocket_allowed_origins, 'eg' AS consumer_group_prefix, 'latest' AS auto_offset_reset,
        false AS schema_validation, 'active' AS status, now() AS created_at, now() AS updated_at
        FROM pg_temp.kafka_connections`, id)
	log := zap.NewNop()
	pool := stream.NewProviderPool(stream.Settings{}, log)
	defer pool.Close()
	cm := service.NewConfigManager(repository.NewEventApiRepository(db, log), pool, log)
	if err := cm.LoadAll(ctx); err != nil {
		t.Fatal(err)
	}
	check := func(stage string, want, total int) {
		t.Helper()
		h := NewHealth(HealthDeps{DB: db, RulesLoaded: func() bool { return true }, EventAPIs: cm.ListAll})
		status, body := ready(t, h)
		if status != want || body.Connections.Total != total || body.Connections.Reachable != 0 {
			t.Errorf("%s: got HTTP %d and %+v, want HTTP %d with %d in use", stage, status, body.Connections, want, total)
		}
		if _, ok := cm.GetBySlug("orders"); ok {
			t.Errorf("%s: unavailable API was routed", stage)
		}
		if _, ok := cm.GetByID(id); ok || len(cm.ListWebhookEnabled()) != 0 {
			t.Errorf("%s: handed out an unavailable provider", stage)
		}
	}
	check("startup", http.StatusServiceUnavailable, 1)
	if err := cm.LoadAll(ctx); err != nil {
		t.Fatal(err)
	}
	check("reload", http.StatusServiceUnavailable, 1)
	exec("UPDATE pg_temp.event_apis SET status='draft'")
	if err := cm.LoadAll(ctx); err != nil {
		t.Fatal(err)
	}
	check("draft", http.StatusOK, 0)
	exec("UPDATE pg_temp.event_apis SET status='active'")
	exec("UPDATE pg_temp.kafka_connections SET is_active=false")
	if err := cm.LoadAll(ctx); err != nil {
		t.Fatal(err)
	}
	check("disabled connection", http.StatusOK, 0)
}
