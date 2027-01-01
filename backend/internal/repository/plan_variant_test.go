// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository_test

// The configuration a stream that enforces plans receives (P1b-2): the
// generic kinds and the derived ones, with the lease state, from one read.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/fuseone/api-gateway/internal/repository"
)

func (f *planFixture) incarnation(env uuid.UUID) uuid.UUID {
	return f.id(`SELECT incarnation FROM plan_access_generations WHERE environment_id = $1`, env)
}

// The variant carries every generic kind and the three derived ones, at
// the configuration revision and materialized generation of the same read,
// with the lease state of that read.
func TestPlanVariantIsOneRead(t *testing.T) {
	f := newPlanFixture(t)
	gold := f.plan(f.api, "gold", "api_key", "published")
	sub := f.sub(gold, f.app("shop", f.person("ana")), f.hml, "accepted")
	f.key(sub)
	f.acceptWindow(f.hml)
	f.deployPlans(f.api, f.hml, gold)
	g := repository.NewGatewayConfigRepository(f.pool)
	// A store that checks (here, nothing): the environment has an adhered API.
	g.SetChangeGuard(func(context.Context, pgx.Tx, uuid.UUID) error { return nil })
	if _, err := g.Put(f.ctx, f.hml, "routes", "r1", json.RawMessage(`{"id":"r1","uri":"/orders/*"}`)); err != nil {
		t.Fatal(err)
	}
	r := f.repo()
	gen, err := r.Project(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}

	v, err := r.PlanVariant(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	if v.Revision != f.configRevision(f.hml) || v.State.ConfigRevision != v.Revision ||
		v.State.Materialized != gen || v.State.Desired != gen || v.State.Incarnation != f.incarnation(f.hml) {
		t.Fatalf("variant %d, state %+v, generation %d", v.Revision, v.State, gen)
	}
	if err := v.State.Grantable(); err != nil || !v.Complete {
		t.Fatalf("grantable %v, complete %v", err, v.Complete)
	}
	var body map[string][]json.RawMessage
	if err := json.Unmarshal(v.JSON, &body); err != nil {
		t.Fatal(err)
	}
	for _, k := range append([]string{"routes", "services", "consumers"}, repository.PlanKinds...) {
		if _, ok := body[k]; !ok {
			t.Fatalf("no %s in %s", k, v.JSON)
		}
	}
	if len(body["routes"]) != 1 || len(body["plan_manifests"]) != 1 || len(body["plans"]) != 1 || len(body["plan_access"]) != 1 {
		t.Fatalf("variant %s", v.JSON)
	}

	// The generic snapshot still holds no derived kind.
	snap, err := g.Snapshot(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(snap.JSON, &generic); err != nil {
		t.Fatal(err)
	}
	for _, k := range repository.PlanKinds {
		if _, ok := generic[k]; ok {
			t.Fatalf("generic snapshot holds %s", k)
		}
	}

	// A change not projected yet: the variant is the materialized one, and
	// its state says so.
	f.key(sub)
	v, err = r.PlanVariant(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(v.State.Grantable(), repository.ErrLeaseNotConverged) || v.State.Materialized != gen {
		t.Fatalf("unprojected change: %+v", v.State)
	}
}

// A derived set whose parts do not meet is incomplete: a manifest naming a
// plan pair absent from the plans, or access to a plan not there.
func TestPlanVariantTellsAnIncompleteSet(t *testing.T) {
	f := newPlanFixture(t)
	gold := f.plan(f.api, "gold", "api_key", "published")
	sub := f.sub(gold, f.app("shop", f.person("ana")), f.hml, "accepted")
	f.key(sub)
	f.acceptWindow(f.hml)
	f.deployPlans(f.api, f.hml, gold)
	r := f.repo()
	if _, err := r.Project(f.ctx, f.hml); err != nil {
		t.Fatal(err)
	}
	f.exec(`DELETE FROM plan_projection_resources WHERE environment_id = $1 AND kind = 'plans'`, f.hml)
	v, err := r.PlanVariant(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	if v.Complete {
		t.Fatalf("a manifest without its plans is complete: %s", v.JSON)
	}

	// The pair is there but at another revision.
	f.exec(`INSERT INTO plan_projection_resources (environment_id, kind, resource_id, value, revision)
		VALUES ($1, 'plans', $2, jsonb_build_object('id', $2::text, 'revision', 9), 1)`, f.hml, gold.String())
	if v, err = r.PlanVariant(f.ctx, f.hml); err != nil || v.Complete {
		t.Fatalf("revision mismatch complete: %v %v", v.Complete, err)
	}
}

// The environments whose access generation is ahead of its projection.
func TestPendingProjections(t *testing.T) {
	f := newPlanFixture(t)
	gold := f.plan(f.api, "gold", "api_key", "published")
	f.deployPlans(f.api, f.hml, gold)
	r := f.repo()
	pending, err := r.PendingProjections(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pending, f.hml) || slices.Contains(pending, f.prd) {
		t.Fatalf("pending %v (hml %s)", pending, f.hml)
	}
	if _, err := r.Project(f.ctx, f.hml); err != nil {
		t.Fatal(err)
	}
	if pending, err = r.PendingProjections(f.ctx); err != nil || slices.Contains(pending, f.hml) {
		t.Fatalf("after projecting: %v %v", pending, err)
	}
}
