// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository_test

import (
	"encoding/json"
	"testing"

	"github.com/fuseone/api-gateway/internal/repository"
)

// A missing row is different from a deliberate empty set. In particular,
// the last plan closing leaves a manifest with zero pairs.
func TestReviewVariantEffectiveSet(t *testing.T) {
	for _, tc := range []struct{ name, change string }{
		{"empty manifest missing", "DELETE FROM plan_projection_resources WHERE environment_id=$1 AND kind='plan_manifests'"},
		{"manifest missing", "DELETE FROM plan_projection_resources WHERE environment_id=$1 AND kind='plan_manifests'"},
		{"wrong deployment", "UPDATE plan_projection_resources SET value=jsonb_set(value,'{deployment_revision}','999') WHERE environment_id=$1 AND kind='plan_manifests'"},
		{"pairs missing", "UPDATE plan_projection_resources SET value=value-'plans' WHERE environment_id=$1 AND kind='plan_manifests'"},
		{"wrong API", "UPDATE plan_projection_resources SET value=jsonb_set(value,'{api_id}',to_jsonb(gen_random_uuid())) WHERE environment_id=$1 AND kind='plans'"},
		{"access missing", "DELETE FROM plan_projection_resources WHERE environment_id=$1 AND kind='plan_access'"},
		{"key missing", "UPDATE plan_projection_resources SET value=jsonb_set(value,'{keys}','[]') WHERE environment_id=$1 AND kind='plan_access'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanFixture(t)
			f.acceptWindow(f.hml)
			if tc.name == "empty manifest missing" {
				f.deployPlans(f.api, f.hml)
			} else {
				gold := f.plan(f.api, "gold", "api_key", "published")
				f.key(f.sub(gold, f.app("shop", f.person("ana")), f.hml, "accepted"))
				f.deployPlans(f.api, f.hml, gold)
			}
			r := f.repo()
			if _, err := r.Project(f.ctx, f.hml); err != nil {
				t.Fatal(err)
			}
			before, err := r.PlanVariant(f.ctx, f.hml)
			if err != nil || !before.Complete || before.State.Grantable() != nil {
				t.Fatalf("before: %v, complete %v, grantable %v", err, before.Complete, before.State.Grantable())
			}
			tag, err := f.pool.Exec(f.ctx, tc.change, f.hml)
			if err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("fixture: %v, %v", tag, err)
			}
			after, err := r.PlanVariant(f.ctx, f.hml)
			if err != nil {
				t.Fatal(err)
			}
			if after.Complete && after.State.Grantable() == nil {
				t.Fatalf("inconsistent projection eligible at revision %d, generation %d", after.Revision, after.State.Materialized)
			}
		})
	}
}

// Route order breaks ties in the gateway. A capability must not change it.
func TestReviewVariantKeepsRouteOrder(t *testing.T) {
	f := newPlanFixture(t)
	g := repository.NewGatewayConfigRepository(f.pool)
	for id, route := range map[string]string{
		"a": `{"id":"a","uri":"/same","name":"first"}`,
		"b": `{"id":"b","uri":"/same"}`,
	} {
		if _, err := g.Put(f.ctx, f.hml, "routes", id, json.RawMessage(route)); err != nil {
			t.Fatal(err)
		}
	}
	plain, err := g.Snapshot(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	variant, err := f.repo().PlanVariant(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	routes := func(raw json.RawMessage) string { return string(decode[map[string]json.RawMessage](t, raw)["routes"]) }
	if routes(plain.JSON) != routes(variant.JSON) {
		t.Fatalf("plain %s, plans %s", routes(plain.JSON), routes(variant.JSON))
	}
}
