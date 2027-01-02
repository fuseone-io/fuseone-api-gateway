// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// served reads the (plan, revision) pairs the API's deployment in the
// fixture's environment records.
func (f *adhesionFixture) served(api uuid.UUID) map[uuid.UUID]int {
	f.t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT dp.plan_id, dp.revision FROM api_deployment_plans dp
		JOIN api_deployments d ON d.id = dp.api_deployment_id
		WHERE d.api_definition_id = $1 AND d.environment_id = $2`, api, f.env)
	f.must(err)
	defer rows.Close()
	out := map[uuid.UUID]int{}
	for rows.Next() {
		var id uuid.UUID
		var rev int
		f.must(rows.Scan(&id, &rev))
		out[id] = rev
	}
	f.must(rows.Err())
	return out
}

// plan creates a plan of api and, unless staged, publishes it.
func (f *adhesionFixture) plan(api uuid.UUID, slug, security string, staged bool) *model.Plan {
	f.t.Helper()
	p, err := f.plans.CreatePlan(f.ctx, f.admin, api, PlanInput{Slug: slug, Security: security, Name: slug})
	f.must(err)
	if staged {
		return p
	}
	p, err = f.plans.PublishPlan(f.ctx, f.admin, p.ID, p.Version)
	f.must(err)
	return p
}

// A deployment in plans mode records the latest revision of each plan
// published or deprecated then, never a staged or closed one. A plan
// published or revised later is served from the next deployment.
func TestADeploymentInPlansModeRecordsThePlansItServes(t *testing.T) {
	f := newAdhesionFixture(t, true)
	api := f.api(`[]`)
	gold := f.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	f.plan(api.ID, "draft", model.PlanSecurityAPIKey, true)
	old := f.plan(api.ID, "old", model.PlanSecurityAPIKey, false)
	old, _, err := f.plans.ClosePlan(f.ctx, old.ID, old.Version)
	f.must(err)

	if _, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	if got, want := f.served(api.ID), map[uuid.UUID]int{gold.ID: 1}; !maps.Equal(got, want) {
		t.Fatalf("after adhering: %v, want %v", got, want)
	}

	// A revision of gold and a new plan wait for the next deployment.
	cur, err := f.plans.GetPlan(f.ctx, gold.ID)
	f.must(err)
	cur, err = f.plans.UpdateDraft(f.ctx, gold.ID, cur.Version, []byte(`{"flows":[{"id":"quota","request":[
		{"id":"q1","name":"limit-count","config":{"count":100,"time_window":60}}]}]}`))
	f.must(err)
	_, _, err = f.plans.FreezeRevision(f.ctx, f.admin, gold.ID, cur.Version)
	f.must(err)
	silver := f.plan(api.ID, "silver", model.PlanSecurityAPIKey, false)
	if got, want := f.served(api.ID), map[uuid.UUID]int{gold.ID: 1}; !maps.Equal(got, want) {
		t.Fatalf("before redeploying: %v, want %v", got, want)
	}

	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	want := map[uuid.UUID]int{gold.ID: 2, silver.ID: 1}
	if got := f.served(api.ID); !maps.Equal(got, want) {
		t.Fatalf("after redeploying: %v, want %v", got, want)
	}

	// The projection serves what the deployment records.
	repo := repository.NewPlanRepository(f.pool)
	_, err = repo.Project(f.ctx, f.env)
	f.must(err)
	if n := f.scalar(`SELECT count(*) FROM plan_projection_resources WHERE environment_id = $1 AND kind = 'plans'`, f.env); n != 2 {
		t.Fatalf("%d plans projected, want 2", n)
	}

	// A deprecated plan stays; a closed one leaves the projection at once
	// and the record at the next deployment.
	s, err := f.plans.GetPlan(f.ctx, silver.ID)
	f.must(err)
	_, err = f.plans.SetPlanStatus(f.ctx, silver.ID, s.Version, "deprecate")
	f.must(err)
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	if got := f.served(api.ID); !maps.Equal(got, want) {
		t.Fatalf("after deprecating: %v, want %v", got, want)
	}
	s, err = f.plans.GetPlan(f.ctx, silver.ID)
	f.must(err)
	_, _, err = f.plans.ClosePlan(f.ctx, silver.ID, s.Version)
	f.must(err)
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	if got, want := f.served(api.ID), map[uuid.UUID]int{gold.ID: 2}; !maps.Equal(got, want) {
		t.Fatalf("after closing: %v, want %v", got, want)
	}
}

// A redeployment that serves the same pairs leaves them as they were:
// it does not advance the access generation on its own.
func TestARedeploymentWithTheSamePlansRewritesNoPair(t *testing.T) {
	f := newAdhesionFixture(t, true)
	api := f.api(`[]`)
	f.plan(api.ID, "gold", model.PlanSecurityAPIKey, false)
	if _, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	xmin := func() string {
		var x string
		f.must(f.pool.QueryRow(f.ctx, `SELECT string_agg(dp.xmin::text, ',') FROM api_deployment_plans dp
			JOIN api_deployments d ON d.id = dp.api_deployment_id
			WHERE d.api_definition_id = $1 AND d.environment_id = $2`, api.ID, f.env).Scan(&x))
		return x
	}
	before := xmin()
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	if after := xmin(); after != before {
		t.Fatalf("pairs rewritten: %s → %s", before, after)
	}
}

// The first adhesion in an environment needs the operator's confirmation
// that the traffic nodes out of view were retired, and no connected
// gateway serving the environment without plans. Later adhesions there
// need neither: a gateway without plans gets the stubs.
func TestTheFirstAdhesionInAnEnvironmentNeedsTheOperatorAndReadyGateways(t *testing.T) {
	f := newAdhesionFixture(t, true)
	first := f.api(`[]`)

	if _, _, err := f.svc.AdhereChecked(f.ctx, first.ID, f.env, &f.admin, PlansActivation{Allowed: true}); !errors.Is(err, ErrActivationUnconfirmed) {
		t.Fatalf("unconfirmed: %v", err)
	}
	if _, _, err := f.svc.AdhereChecked(f.ctx, first.ID, f.env, &f.admin, PlansActivation{Confirmed: true}); !errors.Is(err, ErrActivationForbidden) {
		t.Fatalf("not allowed: %v", err)
	}
	if f.adhered(first.ID) || f.scalar(`SELECT count(*) FROM api_deployments WHERE api_definition_id = $1`, first.ID) != 0 {
		t.Fatal("an unconfirmed activation wrote something")
	}

	s := newStatusStreams(f)
	_, legacyStream := s.open("old-gw")
	confirmed := PlansActivation{Allowed: true, Confirmed: true}
	_, _, err := f.svc.AdhereChecked(f.ctx, first.ID, f.env, &f.admin, confirmed)
	var notReady *GatewaysNotReadyError
	if !errors.As(err, &notReady) || !errors.Is(err, ErrGatewaysNotReady) {
		t.Fatalf("with a gateway without plans: %v", err)
	}
	if got := notReady.Waiting; len(got) != 1 || got[0].DataPlane != "old-gw" || got[0].Reason != repository.WaitLegacyGateway {
		t.Fatalf("waiting %+v", got)
	}
	if f.adhered(first.ID) {
		t.Fatal("adhered with a gateway without plans")
	}

	// Retired: its stream closed. A gateway that enforces plans and
	// refuses to start offline from its cache, even one not serving yet,
	// does not hold the activation.
	f.must(s.streams.Close(f.ctx, legacyStream))
	s.open("new-gw", repository.CapabilityAPIPlans, repository.CapabilityCacheStartRefuse)
	def, activated, err := f.svc.AdhereChecked(f.ctx, first.ID, f.env, &f.admin, confirmed)
	if err != nil || def == nil || !activated || !f.adhered(first.ID) {
		t.Fatalf("activation: %v, activated %v, adhered %v", err, activated, f.adhered(first.ID))
	}

	// Later adhesions are not activations: they need neither the
	// permission nor the confirmation.
	s.open("old-again")
	second := &model.ApiDefinition{Name: "invoices", SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: []byte(`{"name":"invoices","context_path":"/invoices","endpoint":{"nodes":{"backend:80":1}},` +
			`"flows":[{"id":"f1","name":"list","entrypoint":{"uri":"/list","methods":["GET"]},"policies":[]}]}`)}
	f.must(f.defs.Create(f.ctx, second))
	if _, activated, err := f.svc.AdhereChecked(f.ctx, second.ID, f.env, &f.admin, PlansActivation{}); err != nil || activated {
		t.Fatalf("second adhesion: %v, activated %v", err, activated)
	}
	if !f.adhered(second.ID) {
		t.Fatal("second API not adhered")
	}
	// Adhering again is a redeployment, not an activation.
	if _, activated, err := f.svc.AdhereChecked(f.ctx, first.ID, f.env, &f.admin, PlansActivation{}); err != nil || activated {
		t.Fatalf("again: %v, activated %v", err, activated)
	}
}

// A gateway an earlier control plane serves cannot be told apart: it
// holds the activation too.
func TestAnUndeclaredGatewayHoldsTheActivation(t *testing.T) {
	f := newAdhesionFixture(t, true)
	api := f.api(`[]`)
	s := newStatusStreams(f)
	dp, err := s.dps.Register(f.ctx, f.env, "seen", "seen-serial", time.Now().Add(time.Hour))
	f.must(err)
	_, err = f.pool.Exec(f.ctx, `UPDATE data_planes SET stream_id = 'elsewhere', last_seen_at = NOW() WHERE id = $1`, dp.ID)
	f.must(err)
	_, _, err = f.svc.AdhereChecked(f.ctx, api.ID, f.env, &f.admin, PlansActivation{Allowed: true, Confirmed: true})
	var notReady *GatewaysNotReadyError
	if !errors.As(err, &notReady) {
		t.Fatalf("got %v", err)
	}
	reasons := []string{}
	for _, w := range notReady.Waiting {
		reasons = append(reasons, w.Reason)
	}
	if !slices.Contains(reasons, repository.WaitUndeclaredControlPlane) {
		t.Fatalf("reasons %v", reasons)
	}
}
