// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/testdb"
)

// pgx can report failure only after Next. Keep one connection so each
// statement is already prepared when a schema change invalidates it.
func TestListsReportInvalidatedQueries(t *testing.T) {
	ctx := context.Background()
	_, dsn := testdb.Pool(t)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, tc := range []struct {
		name, ddl string
		list      func() error
	}{
		{"environments", "ALTER TABLE environments RENAME COLUMN metrics_url TO old_metrics_url", func() error {
			_, err := NewEnvironmentRepository(pool).List(ctx)
			return err
		}},
		{"definitions", "ALTER TABLE api_definitions RENAME COLUMN route_ids TO apisix_route_ids", func() error {
			_, _, err := NewApiDefinitionRepository(pool).List(ctx, 1, 10, "", "", "", "")
			return err
		}},
		{"deployments", "ALTER TABLE api_deployments RENAME COLUMN service_id TO apisix_service_id", func() error {
			_, err := NewApiDeploymentRepository(pool).ListByAPI(ctx, uuid.Nil)
			return err
		}},
		{"events", "ALTER TABLE event_apis RENAME COLUMN plugins TO apisix_plugins", func() error {
			_, err := NewEventApiRepository(pool).List(ctx)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.list(); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, tc.ddl); err != nil {
				t.Fatal(err)
			}
			if err := tc.list(); err == nil {
				t.Error("list succeeded after its column disappeared")
			}
		})
	}
}
