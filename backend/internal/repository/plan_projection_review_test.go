// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
)

func (f *planFixture) projectForReview(env uuid.UUID) {
	f.t.Helper()
	if _, err := f.repo().Project(f.ctx, env); err != nil {
		f.t.Fatal(err)
	}
}

func (f *planFixture) reviewManifest(env uuid.UUID) manifest {
	f.t.Helper()
	return decode[manifest](f.t, f.stored(env)["plan_manifests"][f.api.String()])
}

// A14. A change to the API's plan settings is a draft. Even a new
// projection forced by a real access change must use the deployed values.
func TestReviewProjectionFreezesAPISettingsPerDeployment(t *testing.T) {
	f := newPlanFixture(t)
	plan := f.plan(f.api, "pro", "api_key", "published")
	f.exec(`INSERT INTO api_plan_settings(api_definition_id,filter)
        VALUES ($1,'{"mode":"deny","rules":[{"id":"one","paths":["/internal/*"]}]}')`, f.api)
	dep := f.deployPlans(f.api, f.hml, plan)
	f.deployPlans(f.api, f.prd, plan)
	f.projectForReview(f.hml)
	f.projectForReview(f.prd)
	before := f.reviewManifest(f.prd)
	f.exec(`UPDATE api_plan_settings SET filter=NULL, upstream_authorization='passthrough' WHERE api_definition_id=$1`, f.api)
	f.acceptWindow(f.prd)
	f.projectForReview(f.prd)
	current := f.reviewManifest(f.prd)
	if current.DeploymentRevision != before.DeploymentRevision || current.UpstreamAuthorization != "reserved" || !strings.Contains(string(current.Filter), "/internal/") {
		t.Error("draft replaced deployed filter or authorization policy without a deployment")
	}
	f.exec("UPDATE api_deployments SET deployed_at=deployed_at + interval '1 second' WHERE id=$1", dep)
	f.projectForReview(f.hml)
	updated := f.reviewManifest(f.hml)
	if updated.UpstreamAuthorization != "passthrough" || string(updated.Filter) != "null" || updated.DeploymentRevision != 2 {
		t.Fatal("redeploy did not capture current settings")
	}
	f.exec("DELETE FROM api_plan_settings WHERE api_definition_id=$1", f.api)
	f.acceptWindow(f.hml)
	f.projectForReview(f.hml)
	if f.reviewManifest(f.hml).UpstreamAuthorization != "passthrough" {
		t.Fatal("deleting draft changed deployed settings")
	}
}

// A18. Project must not turn absence into apparent convergence. The
// projector is the scheduled path that will follow an access change.
func TestReviewProjectionDoesNotHealMissingGenerationAsZero(t *testing.T) {
	f := newPlanFixture(t)
	p := f.plan(f.api, "pro", "api_key", "published")
	s := f.sub(p, f.app("shop", f.person("ana")), f.hml, "accepted")
	k := f.key(s)
	f.acceptWindow(f.hml)
	f.deployPlans(f.api, f.hml, p)
	f.projectForReview(f.hml)
	f.exec("UPDATE plan_keys SET revoked_at=NOW(),revoked_reason='test' WHERE id=$1", k)
	f.exec("DELETE FROM plan_access_generations WHERE environment_id=$1", f.hml)
	r := f.repo()
	if _, err := r.Project(f.ctx, f.hml); !errors.Is(err, repository.ErrLeaseNoGeneration) {
		t.Errorf("projection without generation: %v", err)
	}
	st, err := r.LeaseState(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	if st.HasGeneration || !errors.Is(st.Grantable(), repository.ErrLeaseNoGeneration) {
		t.Error("the projector made the old projection eligible for a lease")
	}
	f.exec("INSERT INTO plan_access_generations(environment_id) VALUES($1) ON CONFLICT DO NOTHING", f.hml)
	st, err = r.LeaseState(f.ctx, f.hml)
	if err != nil || st.Grantable() == nil {
		t.Fatalf("new 0,0 row cannot attest deployed rules: %v", err)
	}
	f.exec("UPDATE plan_access_generations SET desired=desired+1 WHERE environment_id=$1", f.hml)
	f.projectForReview(f.hml)
	a := decode[projectedAccess](t, f.stored(f.hml)["plan_access"][s.String()])
	if len(a.Keys) != 0 {
		t.Fatal("revoked key in regenerated access")
	}
}

func TestReviewProjectionDoesNotInventLostRevision(t *testing.T) {
	f := newPlanFixture(t)
	f.acceptWindow(f.hml)
	f.deployPlans(f.api, f.hml, f.plan(f.api, "free", "keyless", "published"))
	f.projectForReview(f.hml)
	f.exec("DELETE FROM gateway_config_revisions WHERE environment_id=$1", f.hml)
	if _, err := f.repo().Project(f.ctx, f.hml); !errors.Is(err, repository.ErrLeaseNoRevision) {
		t.Errorf("lost revision: %v", err)
	}
	st, err := f.repo().LeaseState(f.ctx, f.hml)
	if err != nil || !errors.Is(st.Grantable(), repository.ErrLeaseNoRevision) {
		t.Fatal("loss of revision made a lease possible")
	}
}

// A18. After recreation even the very same generation number no longer
// identifies the input of a pending projection.
func TestReviewProjectionRejectsReusedGeneration(t *testing.T) {
	f := newPlanFixture(t)
	p := f.plan(f.api, "pro", "api_key", "published")
	s := f.sub(p, f.app("shop", f.person("ana")), f.hml, "accepted")
	k := f.key(s)
	f.deployPlans(f.api, f.hml, p)
	r := f.repo()
	old, err := r.ReadProjection(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	f.exec("DELETE FROM plan_keys WHERE id=$1", k)
	f.exec("DELETE FROM plan_access_generations WHERE environment_id=$1", f.hml)
	f.exec("INSERT INTO plan_access_generations(environment_id,desired) VALUES($1,$2)", f.hml, old.Generation)
	if _, err := r.StoreProjection(f.ctx, old); !errors.Is(err, repository.ErrProjectionStale) {
		t.Fatalf("stored a projection from a different generation row: %v", err)
	}
	f.projectForReview(f.hml)
	a := decode[projectedAccess](t, f.stored(f.hml)["plan_access"][s.String()])
	if len(a.Keys) != 0 {
		t.Fatal("recreated generation replayed removed key")
	}
}

// An old CP reads all gateway_resources by environment without a kind
// allowlist. No derived bytes may be visible to that query, including
// during rollback. Do not log any of the resource values.
func TestReviewProjectionIsInvisibleToPreviousControlPlane(t *testing.T) {
	f := newPlanFixture(t)
	p := f.plan(f.api, "pro", "api_key", "published")
	s := f.sub(p, f.app("shop", f.person("ana")), f.hml, "accepted")
	f.key(s)
	f.deployPlans(f.api, f.hml, p)
	f.projectForReview(f.hml)
	if n := f.int("SELECT count(*) FROM gateway_resources WHERE environment_id=$1 AND kind=ANY($2)", f.hml, repository.PlanKinds); n != 0 {
		t.Errorf("old snapshot query includes %d derived rows", n)
	}
	got := f.stored(f.hml)
	for _, k := range repository.PlanKinds {
		if len(got[k]) != 1 {
			t.Errorf("%s not materialized", k)
		}
	}
}

// A18. A new route or service identity is a change even if the caller
// kept the same definition and timestamp.
func TestReviewProjectionTracksDeploymentIdentity(t *testing.T) {
	for name, set := range map[string]string{
		"api":     "api_definition_id=(SELECT id FROM api_definitions WHERE name='other')",
		"id":      "id=gen_random_uuid()",
		"routes":  `route_ids='["route-new"]'`,
		"service": "service_id='new-service'",
	} {
		t.Run(name, func(t *testing.T) {
			f := newPlanFixture(t)
			f.newAPI("other")
			id := f.deployPlans(f.api, f.hml)
			f.projectForReview(f.hml)
			before := f.desired(f.hml)
			f.exec("UPDATE api_deployments SET "+set+" WHERE id=$1", id)
			if f.desired(f.hml) <= before || f.desired(f.prd) != 0 {
				t.Fatal("deployment changed without invalidating the generation")
			}
			f.projectForReview(f.hml)
			if f.int("SELECT revision FROM api_deployments WHERE environment_id=$1", f.hml) != 2 {
				t.Fatal("unchanged deployment revision")
			}
			if name == "api" && len(f.stored(f.hml)["plan_manifests"][f.api.String()]) != 0 {
				t.Fatal("old API manifest still present")
			}
		})
	}
}

// Budget the complete stored JSON form. Use an exact boundary, not a
// large fixture, and assert the transaction's outcome on both sides.
func TestReviewProjectionFullSnapshotBudget(t *testing.T) {
	f := newPlanFixture(t)
	g := repository.NewGatewayConfigRepository(f.pool)
	v, _ := json.Marshal(map[string]string{"id": "r", "name": strings.Repeat("a", 4096)})
	if _, err := g.Put(f.ctx, f.hml, "routes", "r", v); err != nil {
		t.Fatal(err)
	}
	f.deployPlans(f.api, f.hml, f.plan(f.api, "pro", "api_key", "published"))
	p, err := f.repo().ReadProjection(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	ordinary, err := g.Snapshot(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	all := decode[map[string][]json.RawMessage](t, ordinary.JSON)
	for k, values := range p.Kinds {
		all[k] = []json.RawMessage{}
		for _, v := range values {
			all[k] = append(all[k], v)
		}
	}
	data, err := json.Marshal(all)
	if err != nil {
		t.Fatal(err)
	}
	store := func(budget int) (bool, error) {
		reset := repository.SetPlanProjectionBudget(budget)
		defer reset()
		return f.repo().StoreProjection(f.ctx, p)
	}
	if _, err := store(len(data) - 1); !errors.Is(err, repository.ErrProjectionTooLarge) {
		t.Errorf("accepted over-budget complete snapshot: %v", err)
	}
	if _, m := f.generations(f.hml); m != 0 || f.configRevision(f.hml) != ordinary.Revision || len(f.stored(f.hml)) != 0 {
		t.Fatal("over-budget projection committed")
	}
	if ok, err := store(len(data)); err != nil || !ok {
		t.Fatalf("exact budget failed: %t %v", ok, err)
	}
}
