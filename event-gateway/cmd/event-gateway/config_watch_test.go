// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/metrics"
	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/schema"
	"github.com/fuseone/event-gateway/internal/service"
	"github.com/fuseone/event-gateway/internal/stream"
	"github.com/fuseone/event-gateway/internal/webhook"
)

// watchDB is a pool on a schema of its own, with the two tables the
// Event Gateway reads, so a listener and the queries share them.
func watchDB(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	name := fmt.Sprintf("egwatch_%d", rand.Int64())
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+name+" CASCADE") })

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = name
	cfg.ConnConfig.RuntimeParams["application_name"] = name
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	for _, q := range []string{
		`CREATE TABLE kafka_connections AS SELECT
			gen_random_uuid() AS id, 'kafka' AS connection_type, ARRAY['127.0.0.1:1']::text[] AS brokers,
			'PLAINTEXT' AS security_protocol, NULL::text AS sasl_mechanism, NULL::text AS sasl_username,
			NULL::text AS sasl_password, '{}'::text[] AS nats_urls, NULL::text AS nats_token,
			NULL::text AS nats_nkey_seed, NULL::text AS nats_credentials, false AS nats_jetstream,
			false AS nats_tls, NULL::jsonb AS nats_stream, true AS is_active, NULL::text AS tls_ca_cert,
			NULL::text AS tls_client_cert, NULL::text AS tls_client_key`,
		`CREATE TABLE event_apis AS SELECT
			gen_random_uuid() AS id, 'orders' AS name, '' AS description, 'orders' AS slug,
			id AS kafka_connection_id, 'orders' AS topic_name, true AS rest_produce,
			false AS rest_consume, false AS sse_enabled, false AS websocket_enabled,
			false AS webhook_enabled, false AS websocket_publish, '{}'::text[] AS websocket_allowed_origins,
			'eg' AS consumer_group_prefix, 'latest' AS auto_offset_reset,
			false AS schema_validation, 'active' AS status, now() AS created_at, now() AS updated_at
			FROM kafka_connections`,
	} {
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	return db, name
}

// waitListening waits until the pool's sessions LISTEN on every channel.
func waitListening(t *testing.T, db *pgxpool.Pool, app string, channels ...string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := db.QueryRow(context.Background(), `SELECT count(DISTINCT query) FROM pg_stat_activity
			WHERE application_name = $1 AND query = ANY($2)`, app, func() []string {
			var qs []string
			for _, c := range channels {
				qs = append(qs, "LISTEN "+c)
			}
			return qs
		}()).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == len(channels) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("listening on %d of %v", n, channels)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Editing a connection takes effect without a restart: the notification
// reloads its Event APIs on a new provider, and the old one closes.
func TestConnectionEditTakesEffectWithoutRestart(t *testing.T) {
	db, app := watchDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := zap.NewNop()
	repo := repository.NewEventApiRepository(db, log)
	pool := stream.NewProviderPool(stream.Settings{}, log)
	defer pool.Close()
	configs := service.NewConfigManager(repo, pool, log)
	if err := configs.LoadAll(ctx); err != nil {
		t.Fatal(err)
	}
	before, ok := configs.GetBySlug("orders")
	if !ok {
		t.Fatal("not routed")
	}
	webhooks := repository.NewWebhookRepository(db, log)
	w := configWatch{
		listener: repository.NewPGListener(db, log),
		configs:  configs,
		webhooks: webhook.NewEngine(configs, webhooks, webhook.NewSender(webhooks, metrics.NewCollector(), log), log),
		schemas:  schema.NewValidator(repo, log),
		logger:   log,
	}
	w.run(ctx)
	waitListening(t, db, app, "event_api_config_changed", "kafka_connection_changed")

	var connID uuid.UUID
	if err := db.QueryRow(ctx, `UPDATE kafka_connections SET brokers = '{127.0.0.1:2}' RETURNING id`).Scan(&connID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `SELECT pg_notify('kafka_connection_changed', $1)`, connID.String()); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if api, ok := configs.GetBySlug("orders"); ok && api.Provider != before.Provider {
			if got := api.Connection.Brokers; len(got) != 1 || got[0] != "127.0.0.1:2" {
				t.Fatalf("brokers %v", got)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the connection edit did not take effect")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := before.Provider.Publish(ctx, "orders", stream.PublishRequest{}); !errors.Is(err, stream.ErrClosed) {
		t.Fatalf("the old provider is still open: %v", err)
	}
}

func TestRefreshLoadsSchemaWhenConnectionReturns(t *testing.T) {
	db, _ := watchDB(t)
	ctx := context.Background()
	log := zap.NewNop()
	repo := repository.NewEventApiRepository(db, log)
	pool := stream.NewProviderPool(stream.Settings{}, log)
	defer pool.Close()
	configs := service.NewConfigManager(repo, pool, log)
	hooks := repository.NewWebhookRepository(db, log)
	w := configWatch{
		configs: configs, logger: log, schemas: schema.NewValidator(repo, log),
		webhooks: webhook.NewEngine(configs, hooks, webhook.NewSender(hooks, metrics.NewCollector(), log), log),
	}
	if _, err := db.Exec(ctx, "UPDATE kafka_connections SET is_active=false"); err != nil {
		t.Fatal(err)
	}
	if err := w.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	w.schemas.LoadAll(ctx, configs.ListAll())
	if _, err := db.Exec(ctx, `UPDATE event_apis SET schema_validation=true;
	    CREATE TABLE event_schemas AS SELECT id AS event_api_id, true AS is_active, 1 AS version,
	    '{"type":"integer"}'::jsonb AS schema_content FROM event_apis;
	    UPDATE kafka_connections SET is_active=true`); err != nil {
		t.Fatal(err)
	}
	if err := w.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	api, ok := configs.GetBySlug("orders")
	if !ok {
		t.Fatal("expected restored API")
	}
	if err := w.schemas.Validate(api.ID, []byte("false")); err == nil {
		t.Fatal("active schema missing after refresh")
	}
}

// The connection is active but the provider cannot open. The Event API
// still counts for readiness, so the schema may already be cached. A
// change made before the provider opens must be picked up on recovery.
func TestRefreshReloadsSchemaWhenProviderRecovers(t *testing.T) {
	db, _ := watchDB(t)
	ctx := context.Background()
	log := zap.NewNop()
	repo := repository.NewEventApiRepository(db, log)
	pool := stream.NewProviderPool(stream.Settings{}, log)
	defer pool.Close()
	configs := service.NewConfigManager(repo, pool, log)
	hooks := repository.NewWebhookRepository(db, log)
	w := configWatch{
		configs: configs, logger: log, schemas: schema.NewValidator(repo, log),
		webhooks: webhook.NewEngine(configs, hooks, webhook.NewSender(hooks, metrics.NewCollector(), log), log),
	}

	// An invalid CA makes opening the provider fail deterministically.
	if _, err := db.Exec(ctx, `UPDATE kafka_connections SET security_protocol='SSL', tls_ca_cert='invalid';
	    UPDATE event_apis SET schema_validation=true;
	    CREATE TABLE event_schemas AS SELECT id AS event_api_id, true AS is_active, 1 AS version,
	    '{"type":"boolean"}'::jsonb AS schema_content FROM event_apis`); err != nil {
		t.Fatal(err)
	}
	if err := configs.LoadAll(ctx); err != nil {
		t.Fatal(err)
	}
	if configs.Unavailable() != 1 {
		t.Fatal("expected one active Event API without a provider")
	}
	apis := configs.ListAll()
	w.schemas.LoadAll(ctx, apis)
	if err := w.schemas.Validate(apis[0].ID, []byte("42")); err == nil {
		t.Fatal("expected the initial boolean schema")
	}

	if _, err := db.Exec(ctx, `UPDATE event_schemas SET schema_content='{"type":"integer"}', version=2;
	    UPDATE kafka_connections SET tls_ca_cert=NULL`); err != nil {
		t.Fatal(err)
	}
	if err := w.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	api, ok := configs.GetBySlug("orders")
	if !ok {
		t.Fatal("expected the provider to recover")
	}
	if err := w.schemas.Validate(api.ID, []byte("false")); err == nil {
		t.Error("boolean accepted after the active schema changed to integer")
	}
	if err := w.schemas.Validate(api.ID, []byte("42")); err != nil {
		t.Errorf("valid integer refused after recovery: %v", err)
	}
}
