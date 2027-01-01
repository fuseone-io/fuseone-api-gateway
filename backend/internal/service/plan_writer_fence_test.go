// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"testing"

	"github.com/fuseone/api-gateway/internal/repository"
)

// In an environment where an API adhered, only a writer that checks the
// adhered APIs (or a publication) writes the gateway configuration: an
// earlier binary, which does not, is refused whatever it writes.
func TestAnEarlierWriterCannotChangeAnEnvironmentWithAdheredAPIs(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	d := f.adhere(api)
	fenced := func(what, q string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(f.ctx, q, args...); !isConstraint(err, "plan_writer_checked") {
			t.Fatalf("%s: %v", what, err)
		}
	}
	fenced("a shared cache in a global rule", `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
		VALUES ($1, 'global_rules', 'cache', '{"id":"cache","plugins":{"proxy-cache":{}}}', 1)`, f.env)
	fenced("a route to the API's service", `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
		VALUES ($1, 'routes', 'side', $2, 1)`, f.env, `{"id":"side","uri":"/side/*","service_id":"`+*d.ServiceID+`"}`)
	fenced("new hosts on the API's service", `UPDATE gateway_resources SET value = value || '{"hosts":["elsewhere.example.com"]}'
		WHERE environment_id = $1 AND kind = 'services' AND resource_id = $2`, f.env, *d.ServiceID)
	fenced("the API's service removed", `DELETE FROM gateway_resources WHERE environment_id = $1 AND kind = 'services'`, f.env)

	// The store with its check writes what passes it; without the check it
	// is an earlier writer too.
	_, err := f.store.Put(f.ctx, f.env, "global_rules", "limits", json.RawMessage(`{"id":"limits","plugins":{"limit-count":{"count":9,"time_window":60}}}`))
	f.must(err)
	unchecked := repository.NewGatewayConfigRepository(f.pool)
	if _, err := unchecked.Put(f.ctx, f.env, "global_rules", "other", json.RawMessage(`{"id":"other","plugins":{}}`)); !isConstraint(err, "plan_writer_checked") {
		t.Fatalf("a store without the check: %v", err)
	}
	// Nothing changes where no API adhered.
	elsewhere := newAdhesionFixture(t, false)
	if _, err := elsewhere.pool.Exec(elsewhere.ctx, `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
		VALUES ($1, 'global_rules', 'cache', '{"id":"cache","plugins":{}}', 1)`, elsewhere.env); err != nil {
		t.Fatalf("an environment without adhesion: %v", err)
	}
}
