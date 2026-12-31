// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository_test

// The projection of plan access into the gateway configuration, and the
// read a lease is granted from (P1b).

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
)

func (f *planFixture) repo() *repository.PlanRepository { return repository.NewPlanRepository(f.pool) }

// acceptWindow accepts the default offline window of env.
func (f *planFixture) acceptWindow(env uuid.UUID) {
	f.exec(`UPDATE environments SET plans_offline_window_seconds = 900, plans_window_accepted_at = NOW() WHERE id = $1`, env)
}

// deployPlans deploys api in env in plans mode with these plans at their
// latest revision, and records the adhesion after it, in one transaction.
func (f *planFixture) deployPlans(api, env uuid.UUID, plans ...uuid.UUID) uuid.UUID {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	var dep uuid.UUID
	if err := tx.QueryRow(f.ctx, `INSERT INTO api_deployments (api_definition_id, environment_id, auth_mode, definition_snapshot, deployed_at)
		VALUES ($1, $2, 'plans', '{}', NOW()) RETURNING id`, api, env).Scan(&dep); err != nil {
		f.t.Fatal(err)
	}
	for _, p := range plans {
		if _, err := tx.Exec(f.ctx, `INSERT INTO api_deployment_plans (api_deployment_id, plan_id, revision)
			SELECT $1, id, latest_revision FROM plans WHERE id = $2`, dep, p); err != nil {
			f.t.Fatal(err)
		}
	}
	if _, err := tx.Exec(f.ctx, `INSERT INTO api_plan_adhesions (api_definition_id, environment_id) VALUES ($1, $2)`, api, env); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(f.ctx); err != nil {
		f.t.Fatal(err)
	}
	return dep
}

func (f *planFixture) generations(env uuid.UUID) (desired, materialized int64) {
	f.t.Helper()
	if err := f.pool.QueryRow(f.ctx, `SELECT desired, materialized FROM plan_access_generations WHERE environment_id = $1`, env).
		Scan(&desired, &materialized); err != nil {
		f.t.Fatal(err)
	}
	return
}

func (f *planFixture) configRevision(env uuid.UUID) int64 {
	return f.int(`SELECT COALESCE((SELECT revision FROM gateway_config_revisions WHERE environment_id = $1), 0)`, env)
}

// stored reads the projected resources of env, kind -> id -> value.
func (f *planFixture) stored(env uuid.UUID) map[string]map[string]json.RawMessage {
	f.t.Helper()
	// Permit the regression suite to run before and after moving the
	// projection out of the table the previous CP streams verbatim.
	table := "plan_projection_resources"
	if f.int("SELECT count(*) WHERE to_regclass('plan_projection_resources') IS NULL") != 0 {
		table = "gateway_resources"
	}
	rows, err := f.pool.Query(f.ctx, `SELECT kind, resource_id, value FROM `+table+`
		WHERE environment_id = $1 AND kind = ANY($2)`, env, repository.PlanKinds)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]map[string]json.RawMessage{}
	for rows.Next() {
		var kind, id string
		var v json.RawMessage
		if err := rows.Scan(&kind, &id, &v); err != nil {
			f.t.Fatal(err)
		}
		if out[kind] == nil {
			out[kind] = map[string]json.RawMessage{}
		}
		out[kind][id] = v
	}
	return out
}

func decode[T any](t *testing.T, raw json.RawMessage) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return v
}

// A lease is granted only from one consistent read in which the revision,
// the generation row, its convergence and the accepted window are all
// there. A missing generation row is not a converged 0,0.
func TestLeaseStateNeedsEveryPart(t *testing.T) {
	f := newPlanFixture(t)
	r := f.repo()
	check := func(want error) repository.LeaseState {
		t.Helper()
		s, err := r.LeaseState(f.ctx, f.hml)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Grantable(); !errors.Is(got, want) || (want == nil && got != nil) {
			t.Fatalf("grantable: %v, want %v (%+v)", got, want, s)
		}
		return s
	}

	check(repository.ErrLeaseNoRevision)
	f.exec(`INSERT INTO gateway_config_revisions (environment_id, revision) VALUES ($1, 4)`, f.hml)
	// Accepting the window advances the generation; take its row away.
	f.acceptWindow(f.hml)
	f.exec(`DELETE FROM plan_access_generations WHERE environment_id = $1`, f.hml)
	s := check(repository.ErrLeaseNoGeneration)
	if s.HasGeneration || s.Desired != 0 || s.Materialized != 0 {
		t.Fatalf("a missing row read as present: %+v", s)
	}
	// The same counters, from an existing row, converge.
	f.exec(`INSERT INTO plan_access_generations (environment_id) VALUES ($1)`, f.hml)
	s = check(nil)
	if !s.HasGeneration || s.ConfigRevision != 4 || s.WindowSeconds != 900 || s.Now.IsZero() {
		t.Fatalf("state %+v", s)
	}
	if d := time.Since(s.Now); d < -time.Minute || d > time.Minute {
		t.Fatalf("database time %v", s.Now)
	}
	f.exec(`UPDATE plan_access_generations SET desired = desired + 1 WHERE environment_id = $1`, f.hml)
	check(repository.ErrLeaseNotConverged)
	f.exec(`UPDATE plan_access_generations SET materialized = desired WHERE environment_id = $1`, f.hml)
	check(nil)
	f.exec(`UPDATE environments SET plans_window_accepted_at = NULL WHERE id = $1`, f.hml)
	check(repository.ErrLeaseNoWindow)
	// Another environment is read apart.
	s, err := r.LeaseState(f.ctx, f.prd)
	if err != nil || !errors.Is(s.Grantable(), repository.ErrLeaseNoRevision) {
		t.Fatalf("prd: %+v %v", s, err)
	}
}

type manifest struct {
	ID                    string          `json:"id"`
	DeploymentID          string          `json:"deployment_id"`
	DeploymentRevision    int64           `json:"deployment_revision"`
	KeyHeader             string          `json:"key_header"`
	KeyQuery              *string         `json:"key_query"`
	UpstreamAuthorization string          `json:"upstream_authorization"`
	PreviousKeyHeaders    []string        `json:"previous_key_headers"`
	Filter                json.RawMessage `json:"filter"`
	Plans                 []struct {
		PlanID   string `json:"plan_id"`
		Revision int    `json:"revision"`
	} `json:"plans"`
}

type projectedPlan struct {
	ID       string          `json:"id"`
	Revision int             `json:"revision"`
	APIID    string          `json:"api_id"`
	Security string          `json:"security"`
	Status   string          `json:"status"`
	Filter   json.RawMessage `json:"filter"`
	Flows    json.RawMessage `json:"flows"`
}

type projectedAccess struct {
	ID            string `json:"id"`
	PlanID        string `json:"plan_id"`
	ApplicationID string `json:"application_id"`
	APIID         string `json:"api_id"`
	Keys          []struct {
		ID        string  `json:"id"`
		Verifier  string  `json:"verifier"`
		NotBefore string  `json:"not_before"`
		NotAfter  *string `json:"not_after"`
	} `json:"keys"`
}

// The projection holds exactly the effective set: a manifest per API in
// plans mode, the deployed pairs whose plan is published or deprecated, and
// the accepted subscriptions of active applications of active owners, with
// their live keys and each key's whole interval. It moves materialized to
// the generation it read and the configuration revision with it.
func TestProjectionHoldsTheEffectiveSet(t *testing.T) {
	f := newPlanFixture(t)
	owner := f.person("ana")
	app := f.app("shop", owner)
	gold := f.plan(f.api, "gold", "api_key", "published")
	free := f.plan(f.api, "free", "keyless", "published")
	old := f.plan(f.api, "old", "api_key", "published")
	draft := f.plan(f.api, "draft", "api_key", "staging")
	f.exec(`INSERT INTO plan_revisions (plan_id, revision, security, body, body_hash)
		VALUES ($1, 2, 'api_key', '{"filter":{"mode":"deny","rules":[{"id":"r1","paths":["/admin/*"]}]},"flows":[{"id":"f1","request":[{"id":"p1","name":"limit-count","config":{"count":5,"time_window":60}}],"response":[]}]}', repeat('b', 64))`, gold)
	f.exec(`INSERT INTO api_plan_settings (api_definition_id, key_header, filter) VALUES ($1, 'x-key', '{"mode":"allow","rules":[]}')`, f.api)

	sub := f.sub(gold, app, f.hml, "accepted")
	k1 := f.id(`INSERT INTO plan_keys (subscription_id, verifier, hint, expires_at)
		VALUES ($1, 'sha256:v1:' || repeat('c', 64), 'abcd', NOW() + interval '1 day') RETURNING id`, sub)
	k2 := f.key(sub)
	f.exec(`UPDATE plan_keys SET revoked_at = NOW(), revoked_reason = 'test' WHERE id = $1`, k2)
	f.exec(`UPDATE plan_subscriptions SET starts_at = NOW() + interval '1 hour' WHERE id = $1`, sub)
	paused := f.sub(old, f.app("paused", owner), f.hml, "paused")
	other := f.sub(gold, f.app("other-env", owner), f.prd, "accepted")
	gone := f.person("bia")
	goneSub := f.sub(gold, f.app("gone", gone), f.hml, "accepted")
	f.key(goneSub)
	f.exec(`UPDATE users SET is_active = FALSE WHERE id = $1`, gone)

	dep := f.deployPlans(f.api, f.hml, gold, free, old, draft)
	f.exec(`UPDATE plans SET status = 'closed' WHERE id = $1`, old)
	// A revision frozen after the deployment is not served.
	f.exec(`INSERT INTO plan_revisions (plan_id, revision, security, body, body_hash) VALUES ($1, 3, 'api_key', '{}', repeat('d', 64))`, gold)
	beforeRev := f.configRevision(f.hml)

	gen, err := f.repo().Project(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	desired, materialized := f.generations(f.hml)
	if gen != desired || materialized != desired || desired == 0 {
		t.Fatalf("projected %d, generations %d/%d", gen, desired, materialized)
	}
	if f.configRevision(f.hml) <= beforeRev {
		t.Fatal("the projection did not move the configuration revision")
	}

	got := f.stored(f.hml)
	if len(got["plan_manifests"]) != 1 {
		t.Fatalf("manifests %v", got["plan_manifests"])
	}
	m := decode[manifest](t, got["plan_manifests"][f.api.String()])
	if m.DeploymentID != dep.String() || m.DeploymentRevision < 1 || m.KeyHeader != "x-key" || m.KeyQuery != nil ||
		m.UpstreamAuthorization != "reserved" || m.PreviousKeyHeaders == nil || !strings.Contains(string(m.Filter), `"allow"`) {
		t.Fatalf("manifest %+v", m)
	}
	pairs := map[string]int{}
	for _, p := range m.Plans {
		pairs[p.PlanID] = p.Revision
	}
	if len(pairs) != 2 || pairs[gold.String()] != 2 || pairs[free.String()] != 1 {
		t.Fatalf("manifest plans %v (closed and staging plans must not be effective)", pairs)
	}

	if len(got["plans"]) != 2 {
		t.Fatalf("plans %v", got["plans"])
	}
	g := decode[projectedPlan](t, got["plans"][gold.String()])
	// The deployed revision, not the latest.
	if g.Revision != 2 || g.APIID != f.api.String() || g.Security != "api_key" || g.Status != "published" ||
		!strings.Contains(string(g.Flows), `"limit-count"`) || !strings.Contains(string(g.Filter), `/admin/*`) {
		t.Fatalf("gold %+v", g)
	}
	if fr := decode[projectedPlan](t, got["plans"][free.String()]); fr.Security != "keyless" || string(fr.Flows) != "[]" {
		t.Fatalf("free %+v", fr)
	}
	if _, ok := got["plans"][old.String()]; ok {
		t.Fatal("a closed plan was projected")
	}

	if len(got["plan_access"]) != 1 {
		t.Fatalf("access %v (paused %s, other env %s, inactive owner %s)", got["plan_access"], paused, other, goneSub)
	}
	a := decode[projectedAccess](t, got["plan_access"][sub.String()])
	if a.PlanID != gold.String() || a.ApplicationID != app.String() || a.APIID != f.api.String() || len(a.Keys) != 1 {
		t.Fatalf("access %+v", a)
	}
	key := a.Keys[0]
	if key.ID != k1.String() || !strings.HasPrefix(key.Verifier, "sha256:v1:") || key.NotAfter == nil {
		t.Fatalf("key %+v", key)
	}
	nb, err := time.Parse(time.RFC3339Nano, key.NotBefore)
	if err != nil || time.Until(nb) < 30*time.Minute {
		t.Fatalf("not_before %s must be the later start: %v", key.NotBefore, err)
	}
	raw := string(got["plan_access"][sub.String()])
	if strings.Contains(raw, "ana") || strings.Contains(raw, owner.String()) {
		t.Fatalf("owner data in the projection: %s", raw)
	}

	// The snapshot sent to every data plane does not carry the plan kinds.
	snap, err := repository.NewGatewayConfigRepository(f.pool).Snapshot(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range repository.PlanKinds {
		if strings.Contains(string(snap.JSON), `"`+k+`"`) {
			t.Fatalf("snapshot carries %s", k)
		}
	}

	// Nothing new: a second projection writes nothing.
	rev := f.configRevision(f.hml)
	if again, err := f.repo().Project(f.ctx, f.hml); err != nil || again != gen {
		t.Fatalf("again: %d %v", again, err)
	}
	if f.configRevision(f.hml) != rev {
		t.Fatal("an unchanged projection moved the revision")
	}
}

// Zero effective plans is a manifest with no plans, not a missing one.
func TestProjectionKeepsAManifestWithZeroPlans(t *testing.T) {
	f := newPlanFixture(t)
	gold := f.plan(f.api, "gold", "api_key", "published")
	f.deployPlans(f.api, f.hml, gold)
	if _, err := f.repo().Project(f.ctx, f.hml); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE plans SET status = 'closed' WHERE id = $1`, gold)
	if _, err := f.repo().Project(f.ctx, f.hml); err != nil {
		t.Fatal(err)
	}
	got := f.stored(f.hml)
	m := decode[manifest](t, got["plan_manifests"][f.api.String()])
	if m.ID != f.api.String() || m.Plans == nil || len(m.Plans) != 0 {
		t.Fatalf("manifest %s", got["plan_manifests"][f.api.String()])
	}
	if len(got["plans"]) != 0 || len(got["plan_access"]) != 0 {
		t.Fatalf("left over %v", got)
	}
}

// A projection read before an access change is never stored: the swap
// is conditional on the generation it read, and the result is discarded.
func TestProjectionDiscardsAStaleRead(t *testing.T) {
	f := newPlanFixture(t)
	gold := f.plan(f.api, "gold", "api_key", "published")
	sub := f.sub(gold, f.app("shop", f.person("ana")), f.hml, "accepted")
	k := f.key(sub)
	f.deployPlans(f.api, f.hml, gold)
	r := f.repo()
	if _, err := r.Project(f.ctx, f.hml); err != nil {
		t.Fatal(err)
	}

	stale, err := r.ReadProjection(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE plan_keys SET revoked_at = NOW(), revoked_reason = 'test' WHERE id = $1`, k)
	_, materialized := f.generations(f.hml)
	rev := f.configRevision(f.hml)
	if _, err := r.StoreProjection(f.ctx, stale); !errors.Is(err, repository.ErrProjectionStale) {
		t.Fatalf("stale stored: %v", err)
	}
	if _, m := f.generations(f.hml); m != materialized || f.configRevision(f.hml) != rev {
		t.Fatal("a stale projection moved something")
	}
	if _, err := r.Project(f.ctx, f.hml); err != nil {
		t.Fatal(err)
	}
	a := decode[projectedAccess](t, f.stored(f.hml)["plan_access"][sub.String()])
	if len(a.Keys) != 0 {
		t.Fatalf("a revoked key survived: %+v", a)
	}
}

// A revocation still open when the projection stores waits for nothing it
// holds, and once it commits the stale result is refused.
func TestProjectionRacingARevocation(t *testing.T) {
	f := newPlanFixture(t)
	gold := f.plan(f.api, "gold", "api_key", "published")
	sub := f.sub(gold, f.app("shop", f.person("ana")), f.hml, "accepted")
	k := f.key(sub)
	f.deployPlans(f.api, f.hml, gold)
	r := f.repo()
	if _, err := r.Project(f.ctx, f.hml); err != nil {
		t.Fatal(err)
	}
	stale, err := r.ReadProjection(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}

	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	if _, err := tx.Exec(f.ctx, `UPDATE plan_keys SET revoked_at = NOW(), revoked_reason = 'test' WHERE id = $1`, k); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.StoreProjection(f.ctx, stale)
		done <- err
	}()
	// The store waits on the generation the revocation holds.
	deadline := time.Now().Add(10 * time.Second)
	for f.int(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0 {
		select {
		case err := <-done:
			t.Fatalf("stored before the revocation ended: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the store never waited")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, repository.ErrProjectionStale) {
		t.Fatalf("after the revocation: %v", err)
	}
	if _, m := f.generations(f.hml); m != stale.Generation {
		t.Fatalf("materialized %d", m)
	}
}

// A projection too large to serve is refused whole; the previous one stays
// and gets no new generation.
func TestProjectionTooLargeStoresNothing(t *testing.T) {
	f := newPlanFixture(t)
	gold := f.plan(f.api, "gold", "api_key", "published")
	f.deployPlans(f.api, f.hml, gold)
	r := f.repo()
	gen, err := r.Project(f.ctx, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	restore := repository.SetPlanProjectionBudget(64)
	defer restore()
	f.sub(gold, f.app("shop", f.person("ana")), f.hml, "accepted")
	if _, err := r.Project(f.ctx, f.hml); !errors.Is(err, repository.ErrProjectionTooLarge) {
		t.Fatalf("too large: %v", err)
	}
	if _, m := f.generations(f.hml); m != gen {
		t.Fatalf("materialized moved to %d", m)
	}
	if len(f.stored(f.hml)["plan_access"]) != 0 {
		t.Fatal("part of a refused projection was stored")
	}
}

// What else governs access advances the generation of its environment
// alone: adhering, the deployed pairs, and a
// redeploy in plans mode, which also moves the deployment revision. A
// legacy redeploy moves the revision only.
func TestDeploymentChangesAdvanceTheirEnvironment(t *testing.T) {
	f := newPlanFixture(t)
	gold := f.plan(f.api, "gold", "api_key", "published")
	legacy := f.id(`INSERT INTO api_deployments (api_definition_id, environment_id) VALUES ($1, $2) RETURNING id`, f.api, f.prd)
	prd := f.desired(f.prd)

	step := func(name string, fn func()) {
		t.Helper()
		before := f.desired(f.hml)
		fn()
		if f.desired(f.hml) <= before {
			t.Fatalf("%s did not advance hml", name)
		}
		if f.desired(f.prd) != prd {
			t.Fatalf("%s advanced prd", name)
		}
	}
	var dep uuid.UUID
	step("a plans-mode deployment", func() {
		dep = f.id(`INSERT INTO api_deployments (api_definition_id, environment_id, auth_mode) VALUES ($1, $2, 'plans') RETURNING id`, f.api, f.hml)
	})
	step("adhering", func() {
		f.exec(`INSERT INTO api_plan_adhesions (api_definition_id, environment_id) VALUES ($1, $2)`, f.api, f.hml)
	})
	step("a deployed pair", func() {
		f.exec(`INSERT INTO api_deployment_plans (api_deployment_id, plan_id, revision) VALUES ($1, $2, 1)`, dep, gold)
	})
	rev := f.int(`SELECT revision FROM api_deployments WHERE id = $1`, dep)
	step("a redeploy", func() {
		f.exec(`UPDATE api_deployments SET definition_snapshot = '{"v":2}', deployed_at = NOW() WHERE id = $1`, dep)
	})
	if f.int(`SELECT revision FROM api_deployments WHERE id = $1`, dep) != rev+1 {
		t.Fatal("the redeploy kept the deployment revision")
	}
	// An earlier writer cannot set the revision.
	f.exec(`UPDATE api_deployments SET revision = 1 WHERE id = $1`, dep)
	if f.int(`SELECT revision FROM api_deployments WHERE id = $1`, dep) != rev+1 {
		t.Fatal("the revision was written directly")
	}
	// Draft settings take effect only when deployed in the target environment.
	was := f.desired(f.hml)
	f.exec(`INSERT INTO api_plan_settings (api_definition_id, key_header) VALUES ($1, 'x-key')`, f.api)
	if f.desired(f.hml) != was || f.desired(f.prd) != prd {
		t.Fatal("draft settings advanced a deployed environment")
	}
	step("deployment of plan settings", func() {
		f.exec(`UPDATE api_deployments SET deployed_at=deployed_at+interval '1 second' WHERE id=$1`, dep)
	})
	rev++
	step("leaving", func() {
		f.exec(`DELETE FROM api_plan_adhesions WHERE api_definition_id = $1 AND environment_id = $2`, f.api, f.hml)
	})

	// A sync status change is no redeploy.
	f.exec(`UPDATE api_deployments SET sync_status = 'synced' WHERE id = $1`, dep)
	if f.int(`SELECT revision FROM api_deployments WHERE id = $1`, dep) != rev+1 {
		t.Fatal("a sync status change moved the revision")
	}
	before := f.desired(f.prd)
	f.exec(`UPDATE api_deployments SET definition_snapshot = '{"v":2}', deployed_at = NOW() WHERE id = $1`, legacy)
	if f.int(`SELECT revision FROM api_deployments WHERE id = $1`, legacy) != 2 {
		t.Fatal("a legacy redeploy kept the revision")
	}
	if f.desired(f.prd) != before {
		t.Fatal("a legacy redeploy advanced its environment")
	}
}

// The derived kinds are written by the projection alone: no generic write,
// import or restore takes them, and replacing other kinds leaves them.
func TestGenericWritesLeaveThePlanKinds(t *testing.T) {
	f := newPlanFixture(t)
	gold := f.plan(f.api, "gold", "api_key", "published")
	f.deployPlans(f.api, f.hml, gold)
	if _, err := f.repo().Project(f.ctx, f.hml); err != nil {
		t.Fatal(err)
	}
	g := repository.NewGatewayConfigRepository(f.pool)
	for _, kind := range repository.PlanKinds {
		if _, err := g.Put(f.ctx, f.hml, kind, "x", json.RawMessage(`{"id":"x"}`)); err == nil {
			t.Fatalf("put %s", kind)
		}
		if _, err := g.Delete(f.ctx, f.hml, kind, f.api.String()); err == nil {
			t.Fatalf("delete %s", kind)
		}
		if _, err := g.ReplaceAll(f.ctx, f.hml, map[string]map[string]json.RawMessage{kind: {}}); err == nil {
			t.Fatalf("replace %s", kind)
		}
		if _, _, err := g.ReadAll(f.ctx, f.hml, []string{kind}); err == nil {
			t.Fatalf("export %s", kind)
		}
	}
	before := f.stored(f.hml)
	if _, err := g.ReplaceAll(f.ctx, f.hml, map[string]map[string]json.RawMessage{"routes": {}, "services": {}}); err != nil {
		t.Fatal(err)
	}
	if after := f.stored(f.hml); len(after["plan_manifests"]) != len(before["plan_manifests"]) || len(after["plans"]) != len(before["plans"]) {
		t.Fatalf("an import removed projected resources: %v", after)
	}
}
