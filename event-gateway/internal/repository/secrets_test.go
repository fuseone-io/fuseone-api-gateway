// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/sealing"
)

const (
	vectorKey = "event-gateway-vector"
	// Sealed by the backend with vectorKey (see internal/sealing).
	vector      = "$sealed:v1:hBW54iYy5/EGbt0QGih0GsJT3/DJqYvrbcx6fUeEd21kNLrTGM+/JZU1OYs="
	vectorPlain = "broker-secret-ü"
)

// tempTables shadows the tables the repositories read, on one session.
func tempTables(t *testing.T, secret string) (*pgxpool.Pool, uuid.UUID) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	api := uuid.New()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`CREATE TEMP TABLE kafka_connections AS SELECT
        gen_random_uuid() AS id, 'kafka' AS connection_type, '{k:9092}'::text[] AS brokers,
        'SASL_SSL' AS security_protocol, 'PLAIN'::text AS sasl_mechanism, 'app'::text AS sasl_username,
        $1::text AS sasl_password, '{}'::text[] AS nats_urls, $1::text AS nats_token,
        $1::text AS nats_nkey_seed, $1::text AS nats_credentials, false AS nats_jetstream,
        false AS nats_tls, NULL::jsonb AS nats_stream, true AS is_active, NULL::text AS tls_ca_cert,
        NULL::text AS tls_client_cert, $1::text AS tls_client_key`, []any{secret}},
		{`CREATE TEMP TABLE event_apis AS SELECT
        $1::uuid AS id, 'orders' AS name, '' AS description, 'orders' AS slug,
        id AS kafka_connection_id, 'orders' AS topic_name, true AS rest_produce,
        false AS rest_consume, false AS sse_enabled, false AS websocket_enabled,
        true AS webhook_enabled, false AS websocket_publish, '{}'::text[] AS websocket_allowed_origins,
        'eg' AS consumer_group_prefix, 'latest' AS auto_offset_reset,
        false AS schema_validation, 'active' AS status, now() AS created_at, now() AS updated_at
        FROM pg_temp.kafka_connections`, []any{api}},
		{`CREATE TEMP TABLE webhook_subscriptions AS SELECT
        gen_random_uuid() AS id, $2::uuid AS event_api_id, 'https://h.example.com' AS url,
        $1::text AS secret, '' AS description, '{}'::jsonb AS headers, NULL::jsonb AS retry_policy,
        true AS is_active, '' AS filter_expression, 5 AS circuit_breaker_threshold,
        'closed' AS circuit_status, NULL::timestamptz AS circuit_opened_at, 0 AS consecutive_failures,
        false AS ordered, now() AS created_at, now() AS updated_at`, []any{secret, api}},
	} {
		if _, err := db.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	return db, api
}

// The engine acknowledges the message after recording the matching targets.
// A missing signing key must block sending, without losing the delivery.
func TestWebhookTargetsSurviveAnUnavailableSigningKey(t *testing.T) {
	ctx := context.Background()
	db := outboxDB(t)
	plain, api := newSub(t, db, false)
	signed := uuid.New()
	const filter = "status == paid"
	if _, err := db.Exec(ctx, `INSERT INTO webhook_subscriptions
		(id, event_api_id, url, secret, filter_expression) VALUES ($1, $2, 'http://signed', $3, $4)`,
		signed, api, vector, filter); err != nil {
		t.Fatal(err)
	}
	r := NewWebhookRepository(db, zap.NewNop())
	for name, s := range map[string]*sealing.Sealer{"no key": nil, "wrong key": sealing.New("other")} {
		r.SetSealer(s)
		subs, err := r.ListActiveByEventApiID(ctx, api)
		if err != nil {
			t.Fatal(err)
		}
		targets := make(map[uuid.UUID]string)
		for _, sub := range subs {
			targets[sub.ID] = sub.FilterExpression
		}
		if _, ok := targets[plain]; !ok || targets[signed] != filter || len(subs) != 2 {
			t.Errorf("%s: got %d targets, want both subscriptions with their filters", name, len(subs))
		}
		if sub, err := r.GetSubscriptionByID(ctx, signed); err == nil || sub != nil {
			t.Errorf("%s: sender received a subscription without its signing key", name)
		}
	}
	r.SetSealer(sealing.New(vectorKey))
	if sub, err := r.GetSubscriptionByID(ctx, signed); err != nil || sub.Secret != vectorPlain {
		t.Fatalf("sender after restoring key: %v", err)
	}
}

func TestSealedSecretsAreOpened(t *testing.T) {
	ctx := context.Background()
	db, api := tempTables(t, vector)
	log := zap.NewNop()
	apis := NewEventApiRepository(db, log)
	hooks := NewWebhookRepository(db, log)
	sealer := sealing.New(vectorKey)
	apis.SetSealer(sealer)
	hooks.SetSealer(sealer)

	list, err := apis.ListActive(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("%d APIs, %v", len(list), err)
	}
	c := list[0].Connection
	if c.SealErr != nil {
		t.Fatal(c.SealErr)
	}
	for name, v := range map[string]*string{"sasl_password": c.SASLPassword, "nats_token": c.NATSToken,
		"nats_nkey_seed": c.NATSNKeySeed, "nats_credentials": c.NATSCredentials, "tls_client_key": &c.TLSClientKey} {
		if v == nil || *v != vectorPlain {
			t.Errorf("%s not opened: %v", name, v)
		}
	}
	byID, err := apis.GetByID(ctx, api)
	if err != nil || byID.Connection.SASLPassword == nil || *byID.Connection.SASLPassword != vectorPlain {
		t.Fatalf("GetByID: %v", err)
	}
	subs, err := hooks.ListActiveByEventApiID(ctx, api)
	if err != nil || len(subs) != 1 {
		t.Fatalf("webhooks: %+v %v", subs, err)
	}
	if sub, err := hooks.GetSubscriptionByID(ctx, subs[0].ID); err != nil || sub.Secret != vectorPlain {
		t.Fatalf("sealed webhook secret: %v", err)
	}

	// A connection carries the error instead of its credentials.
	for name, s := range map[string]*sealing.Sealer{"no key": nil, "wrong key": sealing.New("other")} {
		apis.SetSealer(s)
		list, err := apis.ListActive(ctx)
		if err != nil || len(list) != 1 {
			t.Fatalf("%s: %d APIs, %v", name, len(list), err)
		}
		c := list[0].Connection
		if c.SealErr == nil || !strings.Contains(c.SealErr.Error(), "GATEWAY_CONFIG_KEY") {
			t.Errorf("%s: error %v", name, c.SealErr)
		}
		if c.SASLPassword != nil || c.TLSClientKey != "" {
			t.Errorf("%s: sealed values handed on", name)
		}
	}
}

// Values stored in clear, before the backend sealed them, still work.
func TestSecretsInClearAreKept(t *testing.T) {
	ctx := context.Background()
	db, api := tempTables(t, "in-clear")
	log := zap.NewNop()
	apis := NewEventApiRepository(db, log)
	hooks := NewWebhookRepository(db, log)
	list, err := apis.ListActive(ctx)
	if err != nil || len(list) != 1 || list[0].Connection.SealErr != nil || *list[0].Connection.SASLPassword != "in-clear" {
		t.Fatalf("%+v %v", list, err)
	}
	subs, err := hooks.ListActiveByEventApiID(ctx, api)
	if err != nil || len(subs) != 1 {
		t.Fatalf("%+v %v", subs, err)
	}
	if sub, err := hooks.GetSubscriptionByID(ctx, subs[0].ID); err != nil || sub.Secret != "in-clear" {
		t.Fatalf("legacy webhook secret: %v", err)
	}
}
