// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository_test

// The variant's protection digest: what in it can protect or restrict a
// call. A revision that leaves it alone may wait for its projection on a
// stream with a confirmed lease; any other goes at once.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/fuseone/api-gateway/internal/repository"
)

func TestTheProtectionDigestFollowsWhatProtectsACall(t *testing.T) {
	f := newPlanFixture(t)
	gold := f.plan(f.api, "gold", "api_key", "published")
	f.key(f.sub(gold, f.app("shop", f.person("ana")), f.hml, "accepted"))
	f.acceptWindow(f.hml)
	f.deployPlans(f.api, f.hml, gold)
	g := repository.NewGatewayConfigRepository(f.pool)
	g.SetChangeGuard(func(context.Context, pgx.Tx, uuid.UUID) error { return nil })
	bind := func(value string) {
		tx, err := f.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx) //nolint:errcheck
		for _, w := range []struct {
			q    string
			args []any
		}{
			{`SELECT set_config('fuseone.plan_binding_writer', 'publication', true)`, nil},
			{`INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
				SELECT $1, 'routes', 'bound', jsonb_build_object('id', 'bound', 'uri', '/orders/*',
					'plan_binding', jsonb_build_object('api_id', api_definition_id, 'deployment_id', id, 'deployment_revision', revision),
					'plugins', '{"fault-injection":{"abort":{"http_status":503}}}'::jsonb), 1
				FROM api_deployments WHERE environment_id = $1
				ON CONFLICT (environment_id, kind, resource_id) DO NOTHING`, []any{f.hml}},
			{`INSERT INTO plan_bound_routes (environment_id, resource_id, value, revision)
				SELECT $1, resource_id, (value - 'plugins') || jsonb_build_object('plugins', $2::jsonb), 1
				FROM gateway_resources WHERE environment_id = $1 AND kind = 'routes' AND resource_id = 'bound'
				ON CONFLICT (environment_id, kind, resource_id) DO UPDATE SET value = EXCLUDED.value`, []any{f.hml, value}},
		} {
			if _, err := tx.Exec(f.ctx, w.q, w.args...); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	bind(`{}`)
	r := f.repo()
	if _, err := r.Project(f.ctx, f.hml); err != nil {
		t.Fatal(err)
	}
	protection := func() [32]byte {
		v, err := r.PlanVariant(f.ctx, f.hml)
		if err != nil {
			t.Fatal(err)
		}
		return v.Protection
	}
	put := func(kind, id, value string) {
		if _, err := g.Put(f.ctx, f.hml, kind, id, json.RawMessage(value)); err != nil {
			t.Fatal(err)
		}
	}
	base := protection()
	if base == [32]byte{} {
		t.Fatal("no digest")
	}

	// Routing alone: a route under no plan, an upstream, a certificate.
	put("routes", "open", `{"id":"open","uri":"/legacy/*","upstream":{"nodes":{"backend:80":1}}}`)
	put("upstreams", "u1", `{"id":"u1","nodes":{"backend:81":1}}`)
	put("ssls", "s1", `{"id":"s1","snis":["a.example"],"cert":"c","key":"k"}`)
	if got := protection(); got != base {
		t.Fatal("a change to routing alone moved the protection digest")
	}

	// What can protect or restrict a call moves it, each on its own.
	for _, c := range []struct{ what, kind, id, value string }{
		{"a consumer", "consumers", "c1", `{"username":"c1","plugins":{"key-auth":{"key":"x"}}}`},
		{"a global rule", "global_rules", "g1", `{"id":"g1","plugins":{"ip-restriction":{"whitelist":["10.0.0.0/8"]}}}`},
		{"a service", "services", "svc", `{"id":"svc","plugins":{"limit-count":{"count":1,"time_window":60}}}`},
		{"a plugin config", "plugin_configs", "pc", `{"id":"pc","plugins":{"cors":{}}}`},
	} {
		put(c.kind, c.id, c.value)
		got := protection()
		if got == base {
			t.Fatalf("%s left the protection digest alone", c.what)
		}
		base = got
	}
	bind(`{"ip-restriction":{"whitelist":["10.0.0.0/8"]}}`)
	if got := protection(); got == base {
		t.Fatal("a bound route's change left the protection digest alone")
	}
}
