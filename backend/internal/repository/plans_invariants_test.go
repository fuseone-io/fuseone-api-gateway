// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository_test

// Invariants of plans the database keeps for any writer: plain SQL here, no
// service in between, as an earlier binary or a hand-made statement would.
// The bracketed ids name the acceptance scenarios (A01–A21).

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/testdb"
)

type planFixture struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	api  uuid.UUID
	hml  uuid.UUID
	prd  uuid.UUID
}

func newPlanFixture(t *testing.T) *planFixture {
	t.Helper()
	pool, _ := testdb.Pool(t)
	f := &planFixture{t: t, ctx: context.Background(), pool: pool}
	f.api = f.newAPI("orders")
	f.hml = testdb.Env(t, pool, "hml")
	f.prd = testdb.Env(t, pool, "prd")
	return f
}

func (f *planFixture) id(sql string, args ...any) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(f.ctx, sql, args...).Scan(&id); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return id
}

func (f *planFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func (f *planFixture) int(sql string, args ...any) int64 {
	f.t.Helper()
	var n int64
	if err := f.pool.QueryRow(f.ctx, sql, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func (f *planFixture) str(sql string, args ...any) string {
	f.t.Helper()
	var s string
	if err := f.pool.QueryRow(f.ctx, sql, args...).Scan(&s); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return s
}

// refused runs sql and wants it refused by constraint.
func (f *planFixture) refused(constraint, sql string, args ...any) {
	f.t.Helper()
	_, err := f.pool.Exec(f.ctx, sql, args...)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		f.t.Fatalf("%s: want %s, got %v", sql, constraint, err)
	}
	if pg.ConstraintName != constraint {
		f.t.Fatalf("%s: want %s, got %s (%s)", sql, constraint, pg.ConstraintName, pg.Message)
	}
}

func (f *planFixture) newAPI(name string) uuid.UUID {
	return f.id(`INSERT INTO api_definitions (name, definition) VALUES ($1, '{}') RETURNING id`, name)
}

func (f *planFixture) person(name string) uuid.UUID {
	return f.id(`INSERT INTO users (username, display_name, role_id)
		SELECT $1, $1, id FROM roles WHERE name = 'viewer' RETURNING id`, name)
}

func (f *planFixture) service(name string) uuid.UUID {
	return f.id(`INSERT INTO users (username, display_name, role_id, kind)
		SELECT $1, $1, id, $2 FROM roles WHERE name = 'viewer' RETURNING id`, name, "service")
}

func (f *planFixture) app(slug string, owner uuid.UUID) uuid.UUID {
	return f.id(`INSERT INTO applications (slug, name, owner_id) VALUES ($1, $1, $2) RETURNING id`, slug, owner)
}

// plan makes a plan of api with one revision, in status.
func (f *planFixture) plan(api uuid.UUID, slug, security, status string) uuid.UUID {
	id := f.id(`INSERT INTO plans (api_definition_id, slug, security, name) VALUES ($1, $2, $3, $2) RETURNING id`,
		api, slug, security)
	f.revision(id, security)
	switch status {
	case "staging":
	case "published":
		f.exec(`UPDATE plans SET status = 'published' WHERE id = $1`, id)
	case "deprecated", "closed":
		f.exec(`UPDATE plans SET status = 'published' WHERE id = $1`, id)
		f.exec(`UPDATE plans SET status = $2 WHERE id = $1`, id, status)
	}
	return id
}

func (f *planFixture) revision(plan uuid.UUID, security string) {
	f.exec(`INSERT INTO plan_revisions (plan_id, revision, security, body, body_hash)
		SELECT $1, COALESCE(latest_revision, 0) + 1, $2, '{}', repeat('a', 64) FROM plans WHERE id = $1`, plan, security)
}

func (f *planFixture) sub(plan, app, env uuid.UUID, status string) uuid.UUID {
	id := f.id(`INSERT INTO plan_subscriptions (api_definition_id, plan_id, application_id, environment_id)
		SELECT api_definition_id, id, $2, $3 FROM plans WHERE id = $1 RETURNING id`, plan, app, env)
	switch status {
	case "pending":
	case "accepted":
		f.exec(`UPDATE plan_subscriptions SET status = 'accepted' WHERE id = $1`, id)
	case "paused":
		f.exec(`UPDATE plan_subscriptions SET status = 'accepted' WHERE id = $1`, id)
		f.exec(`UPDATE plan_subscriptions SET status = 'paused' WHERE id = $1`, id)
	default:
		f.t.Fatalf("sub status %s", status)
	}
	return id
}

func (f *planFixture) key(sub uuid.UUID) uuid.UUID {
	return f.id(`INSERT INTO plan_keys (subscription_id, verifier, hint)
		VALUES ($1, 'sha256:v1:' || encode(sha256(convert_to($2, 'UTF8')), 'hex'), 'abcd') RETURNING id`,
		sub, uuid.NewString())
}

func (f *planFixture) desired(env uuid.UUID) int64 {
	return f.int(`SELECT COALESCE((SELECT desired FROM plan_access_generations WHERE environment_id = $1), 0)`, env)
}

func (f *planFixture) liveKeys(sub uuid.UUID) int64 {
	return f.int(`SELECT COUNT(*) FROM plan_keys WHERE subscription_id = $1 AND revoked_at IS NULL`, sub)
}

// [A04] One open subscription per application, API and environment.
func TestOneOpenSubscriptionPerApplicationAPIAndEnvironment(t *testing.T) {
	f := newPlanFixture(t)
	owner := f.person("ana")
	a := f.app("app-a", owner)
	pro := f.plan(f.api, "pro", "api_key", "published")
	gold := f.plan(f.api, "gold", "api_key", "published")

	first := f.sub(pro, a, f.hml, "accepted")
	f.refused("plan_subscriptions_open_key", `INSERT INTO plan_subscriptions (api_definition_id, plan_id, application_id, environment_id)
		VALUES ($1, $2, $3, $4)`, f.api, gold, a, f.hml)
	// Another environment is another destination.
	f.sub(gold, a, f.prd, "pending")
	// Another API too.
	customers := f.newAPI("customers")
	f.sub(f.plan(customers, "pro", "api_key", "published"), a, f.hml, "pending")

	f.exec(`UPDATE plan_subscriptions SET status = 'closed' WHERE id = $1`, first)
	f.sub(gold, a, f.hml, "pending")
}

// [A04] A subscription's plan is a plan of its API.
func TestASubscriptionPlanBelongsToItsAPI(t *testing.T) {
	f := newPlanFixture(t)
	a := f.app("app-a", f.person("ana"))
	pro := f.plan(f.api, "pro", "api_key", "published")
	other := f.newAPI("customers")
	f.refused("plan_subscriptions_plan_fkey", `INSERT INTO plan_subscriptions (api_definition_id, plan_id, application_id, environment_id)
		VALUES ($1, $2, $3, $4)`, other, pro, a, f.hml)
	s := f.sub(pro, a, f.hml, "pending")
	f.refused("plan_subscriptions_fixed", `UPDATE plan_subscriptions SET environment_id = $2 WHERE id = $1`, s, f.prd)
}

// [A14] Revisions never change and stay with their plan.
func TestPlanRevisionsNeverChange(t *testing.T) {
	f := newPlanFixture(t)
	p := f.plan(f.api, "pro", "api_key", "published")
	f.refused("plan_revisions_immutable", `UPDATE plan_revisions SET body = '{"x":1}' WHERE plan_id = $1`, p)
	f.refused("plan_revisions_immutable", `DELETE FROM plan_revisions WHERE plan_id = $1`, p)
	f.refused("plan_revisions_sequence", `INSERT INTO plan_revisions (plan_id, revision, security, body, body_hash)
		VALUES ($1, 5, 'api_key', '{}', repeat('b', 64))`, p)
	f.refused("plans_security_fixed", `INSERT INTO plan_revisions (plan_id, revision, security, body, body_hash)
		VALUES ($1, 2, 'keyless', '{}', repeat('b', 64))`, p)
	f.revision(p, "api_key")
	if n := f.int(`SELECT latest_revision FROM plans WHERE id = $1`, p); n != 2 {
		t.Fatalf("latest revision %d", n)
	}

	// A staging plan never published goes with its revisions.
	draft := f.plan(f.api, "draft", "api_key", "staging")
	f.exec(`DELETE FROM plans WHERE id = $1`, draft)
	if n := f.int(`SELECT COUNT(*) FROM plan_revisions WHERE plan_id = $1`, draft); n != 0 {
		t.Fatalf("%d revisions left", n)
	}
}

// [A14] A revision a deployment or a promotion references stays, closed plan or not.
func TestReferencedRevisionsStay(t *testing.T) {
	f := newPlanFixture(t)
	p := f.plan(f.api, "pro", "api_key", "published")
	dep := f.id(`INSERT INTO api_deployments (api_definition_id, environment_id) VALUES ($1, $2) RETURNING id`, f.api, f.hml)
	f.exec(`INSERT INTO api_deployment_plans (api_deployment_id, plan_id, revision) VALUES ($1, $2, 1)`, dep, p)
	f.exec(`UPDATE plans SET status = 'closed' WHERE id = $1`, p)
	f.refused("api_deployment_plans_revision_fkey", `DELETE FROM plans WHERE id = $1`, p)
	f.refused("api_deployment_plans_revision_fkey", `INSERT INTO api_deployment_plans (api_deployment_id, plan_id, revision)
		VALUES ($1, $2, 9)`, dep, f.plan(f.api, "gold", "api_key", "staging"))
}

// The security type is fixed once published: a plan never turns public by an edit.
func TestPlanSecurityIsFixedOncePublished(t *testing.T) {
	f := newPlanFixture(t)
	s := f.id(`INSERT INTO plans (api_definition_id, slug, security, name) VALUES ($1, 's', 'api_key', 's') RETURNING id`, f.api)
	f.exec(`UPDATE plans SET security = 'keyless' WHERE id = $1`, s) // staging, never published: still a draft
	p := f.plan(f.api, "pro", "api_key", "published")
	f.refused("plans_security_fixed", `UPDATE plans SET security = 'keyless' WHERE id = $1`, p)
	f.refused("plans_api_fixed", `UPDATE plans SET api_definition_id = $2 WHERE id = $1`, p, f.newAPI("other"))
}

// [A13] The status machine: closed is terminal, keyless has no deprecation,
// a published plan has a revision, one keyless published per API.
func TestPlanStatusMachine(t *testing.T) {
	f := newPlanFixture(t)
	bare := f.id(`INSERT INTO plans (api_definition_id, slug, security, name) VALUES ($1, 'bare', 'api_key', 'bare') RETURNING id`, f.api)
	f.refused("plans_published_revision", `UPDATE plans SET status = 'published' WHERE id = $1`, bare)
	f.refused("plans_status_transition", `INSERT INTO plans (api_definition_id, slug, security, name, status)
		VALUES ($1, 'x', 'api_key', 'x', 'published')`, f.api)

	closed := f.plan(f.api, "old", "api_key", "closed")
	for _, to := range []string{"published", "deprecated", "staging"} {
		f.refused("plans_status_transition", `UPDATE plans SET status = $2 WHERE id = $1`, closed, to)
	}
	f.refused("plans_status_transition", `INSERT INTO plan_revisions (plan_id, revision, security, body, body_hash)
		VALUES ($1, 2, 'api_key', '{}', repeat('b', 64))`, closed)

	dep := f.plan(f.api, "dep", "api_key", "deprecated")
	f.refused("plans_status_transition", `UPDATE plans SET status = 'published' WHERE id = $1`, dep)

	free := f.plan(f.api, "free", "keyless", "published")
	f.refused("plans_keyless_not_deprecated", `UPDATE plans SET status = 'deprecated' WHERE id = $1`, free)
	second := f.plan(f.api, "free2", "keyless", "staging")
	f.refused("plans_one_keyless_key", `UPDATE plans SET status = 'published' WHERE id = $1`, second)
	// Another API has its own.
	f.plan(f.newAPI("customers"), "free", "keyless", "published")
}

// [A13] Closing a plan ends its access in every environment, at once.
func TestClosingAPlanEndsAccessEverywhere(t *testing.T) {
	f := newPlanFixture(t)
	p := f.plan(f.api, "pro", "api_key", "published")
	a, b := f.app("app-a", f.person("ana")), f.app("app-b", f.person("bia"))
	sh := f.sub(p, a, f.hml, "accepted")
	sp := f.sub(p, b, f.prd, "paused")
	pending := f.sub(p, b, f.hml, "pending")
	f.key(sh)
	f.exec(`UPDATE plan_subscriptions SET status = 'accepted' WHERE id = $1`, sp)
	f.key(sp)
	f.exec(`UPDATE plan_subscriptions SET status = 'paused' WHERE id = $1`, sp)
	hml, prd := f.desired(f.hml), f.desired(f.prd)

	f.exec(`UPDATE plans SET status = 'closed' WHERE id = $1`, p)
	for _, s := range []uuid.UUID{sh, sp, pending} {
		if st := f.str(`SELECT status || ':' || close_reason FROM plan_subscriptions WHERE id = $1`, s); st != "closed:plan_closed" {
			t.Fatalf("subscription %s", st)
		}
		if n := f.liveKeys(s); n != 0 {
			t.Fatalf("%d live keys", n)
		}
	}
	if f.desired(f.hml) <= hml || f.desired(f.prd) <= prd {
		t.Fatal("closing did not advance both environments")
	}
	// Terminal: nothing reopens it.
	f.refused("plan_subscriptions_status_transition", `UPDATE plan_subscriptions SET status = 'accepted' WHERE id = $1`, sh)
	f.refused("plan_subscriptions_plan_open", `INSERT INTO plan_subscriptions (api_definition_id, plan_id, application_id, environment_id)
		VALUES ($1, $2, $3, $4)`, f.api, p, a, f.hml)
}

// [A13] A deprecated plan keeps what it has and takes no more.
func TestDeprecatedPlanKeepsItsSubscriptionsAndTakesNoMore(t *testing.T) {
	f := newPlanFixture(t)
	p := f.plan(f.api, "pro", "api_key", "published")
	a, b, c := f.app("app-a", f.person("ana")), f.app("app-b", f.person("bia")), f.app("app-c", f.person("caio"))
	kept := f.sub(p, a, f.hml, "accepted")
	waiting := f.sub(p, b, f.hml, "pending")
	f.exec(`UPDATE plans SET status = 'deprecated' WHERE id = $1`, p)

	f.refused("plan_subscriptions_plan_open", `UPDATE plan_subscriptions SET status = 'accepted' WHERE id = $1`, waiting)
	f.refused("plan_subscriptions_plan_open", `INSERT INTO plan_subscriptions (api_definition_id, plan_id, application_id, environment_id)
		VALUES ($1, $2, $3, $4)`, f.api, p, c, f.hml)
	// Its pending request can leave the open state, freeing the slot.
	f.exec(`UPDATE plan_subscriptions SET status = 'rejected' WHERE id = $1`, waiting)
	f.exec(`UPDATE plan_subscriptions SET status = 'paused' WHERE id = $1`, kept)
	f.exec(`UPDATE plan_subscriptions SET status = 'accepted' WHERE id = $1`, kept)
	f.key(kept)
}

func TestKeylessPlansTakeNoSubscription(t *testing.T) {
	f := newPlanFixture(t)
	free := f.plan(f.api, "free", "keyless", "published")
	a := f.app("app-a", f.person("ana"))
	f.refused("plan_subscriptions_keyless", `INSERT INTO plan_subscriptions (api_definition_id, plan_id, application_id, environment_id)
		VALUES ($1, $2, $3, $4)`, f.api, free, a, f.hml)
}

// [A12] Disabling the owner revokes every key of their applications, paused
// subscriptions included; enabling them again brings none back.
func TestADisabledOwnerLosesEveryKey(t *testing.T) {
	f := newPlanFixture(t)
	owner := f.person("ana")
	a := f.app("app-a", owner)
	p := f.plan(f.api, "pro", "api_key", "published")
	q := f.plan(f.newAPI("customers"), "pro", "api_key", "published")
	live := f.sub(p, a, f.hml, "accepted")
	f.key(live)
	paused := f.sub(q, a, f.hml, "accepted")
	f.key(paused)
	f.exec(`UPDATE plan_subscriptions SET status = 'paused' WHERE id = $1`, paused)
	before := f.desired(f.hml)

	f.exec(`UPDATE users SET is_active = FALSE WHERE id = $1`, owner)
	if f.liveKeys(live)+f.liveKeys(paused) != 0 {
		t.Fatal("keys survived the owner's suspension")
	}
	if f.desired(f.hml) <= before {
		t.Fatal("no access generation advanced")
	}
	f.refused("plan_subscriptions_application_active", `UPDATE plan_subscriptions SET status = 'accepted' WHERE id = $1`, paused)
	f.refused("plan_subscriptions_application_active", `INSERT INTO plan_subscriptions (api_definition_id, plan_id, application_id, environment_id)
		VALUES ($1, $2, $3, $4)`, f.api, p, a, f.prd)

	f.exec(`UPDATE users SET is_active = TRUE WHERE id = $1`, owner)
	if f.liveKeys(live) != 0 {
		t.Fatal("re-enabling the owner restored a key")
	}
	// A new key must be issued.
	f.key(live)
}

// [A12] A retired service account or a deleted person: their applications
// are archived, their subscriptions closed and their keys revoked.
func TestARetiredOrDeletedOwnerEndsEverything(t *testing.T) {
	f := newPlanFixture(t)
	p := f.plan(f.api, "pro", "api_key", "published")
	sa := f.service("terrakube")
	person := f.person("ana")
	appSA, appP := f.app("app-sa", sa), f.app("app-p", person)
	sSA, sP := f.sub(p, appSA, f.hml, "accepted"), f.sub(p, appP, f.hml, "accepted")
	f.key(sSA)
	f.key(sP)

	f.exec(`UPDATE users SET is_active = FALSE, retired_at = NOW() WHERE id = $1`, sa)
	f.exec(`DELETE FROM users WHERE id = $1`, person)
	for _, s := range []uuid.UUID{sSA, sP} {
		if st := f.str(`SELECT status || ':' || close_reason FROM plan_subscriptions WHERE id = $1`, s); st != "closed:application_archived" {
			t.Fatalf("subscription %s", st)
		}
		if f.liveKeys(s) != 0 {
			t.Fatal("a key survived")
		}
	}
	if st := f.str(`SELECT status || ':' || (owner_id IS NULL)::text FROM applications WHERE id = $1`, appP); st != "archived:true" {
		t.Fatalf("application of the deleted person: %s", st)
	}
	f.refused("applications_status_transition", `UPDATE applications SET status = 'active' WHERE id = $1`, appSA)
	f.refused("applications_owner_active", `INSERT INTO applications (slug, name, owner_id) VALUES ('again', 'again', $1)`, sa)
}

// [A12] Keys only end: their verifier never changes, a grace only shortens,
// revocation is terminal, and a key is issued to an accepted subscription.
func TestPlanKeysOnlyEnd(t *testing.T) {
	f := newPlanFixture(t)
	p := f.plan(f.api, "pro", "api_key", "published")
	a := f.app("app-a", f.person("ana"))
	s := f.sub(p, a, f.hml, "pending")
	f.refused("plan_keys_subscription_accepted", `INSERT INTO plan_keys (subscription_id, verifier, hint)
		VALUES ($1, 'sha256:v1:' || repeat('0', 64), 'abcd')`, s)
	f.exec(`UPDATE plan_subscriptions SET status = 'accepted' WHERE id = $1`, s)
	k1, k2 := f.key(s), f.key(s)

	f.refused("plan_keys_fixed", `UPDATE plan_keys SET verifier = 'sha256:v1:' || repeat('1', 64) WHERE id = $1`, k1)
	f.refused("plan_keys_fixed", `UPDATE plan_keys SET expires_at = NOW() + interval '1 year' WHERE id = $1`, k1)
	f.refused("plan_keys_verifier_key", `INSERT INTO plan_keys (subscription_id, verifier, hint)
		SELECT subscription_id, verifier, 'wxyz' FROM plan_keys WHERE id = $1`, k1)

	f.exec(`UPDATE plan_keys SET replaced_by = $2, grace_until = NOW() + interval '2 hours' WHERE id = $1`, k1, k2)
	f.exec(`UPDATE plan_keys SET grace_until = NOW() + interval '1 hour' WHERE id = $1`, k1)
	f.refused("plan_keys_fixed", `UPDATE plan_keys SET grace_until = NOW() + interval '7 days' WHERE id = $1`, k1)

	f.exec(`UPDATE plan_keys SET revoked_at = NOW(), revoked_reason = 'incident' WHERE id = $1`, k1)
	f.refused("plan_keys_fixed", `UPDATE plan_keys SET revoked_at = NULL, revoked_reason = NULL WHERE id = $1`, k1)
	f.refused("plan_keys_fixed", `UPDATE plan_keys SET grace_until = NOW() WHERE id = $1`, k1)

	f.exec(`UPDATE plan_subscriptions SET status = 'paused' WHERE id = $1`, s)
	f.refused("plan_keys_subscription_accepted", `INSERT INTO plan_keys (subscription_id, verifier, hint)
		VALUES ($1, 'sha256:v1:' || repeat('2', 64), 'abcd')`, s)
}

// [A18] Each change that can alter access advances the environment's
// desired generation in its own transaction, and that environment's only.
func TestEveryAccessChangeAdvancesItsEnvironment(t *testing.T) {
	f := newPlanFixture(t)
	p := f.plan(f.api, "pro", "api_key", "published")
	a := f.app("app-a", f.person("ana"))
	prd := f.desired(f.prd)
	step := func(what, sql string, args ...any) {
		t.Helper()
		before := f.desired(f.hml)
		f.exec(sql, args...)
		if f.desired(f.hml) <= before {
			t.Fatalf("%s did not advance the generation", what)
		}
	}
	var s uuid.UUID
	step("request", `INSERT INTO plan_subscriptions (api_definition_id, plan_id, application_id, environment_id)
		VALUES ($1, $2, $3, $4)`, f.api, p, a, f.hml)
	s = f.id(`SELECT id FROM plan_subscriptions WHERE application_id = $1`, a)
	step("approval", `UPDATE plan_subscriptions SET status = 'accepted' WHERE id = $1`, s)
	before := f.desired(f.hml)
	k := f.key(s)
	if f.desired(f.hml) <= before {
		t.Fatal("issuing did not advance the generation")
	}
	step("window", `UPDATE plan_subscriptions SET ends_at = NOW() + interval '1 day' WHERE id = $1`, s)
	step("pause", `UPDATE plan_subscriptions SET status = 'paused' WHERE id = $1`, s)
	step("revocation", `UPDATE plan_keys SET revoked_at = NOW(), revoked_reason = 'x' WHERE id = $1`, k)
	step("deprecation", `UPDATE plans SET status = 'deprecated' WHERE id = $1`, p)
	if f.desired(f.prd) != prd {
		t.Fatal("another environment advanced")
	}
	if n := f.int(`SELECT materialized FROM plan_access_generations WHERE environment_id = $1`, f.hml); n != 0 {
		t.Fatalf("materialized %d: only the projection writes it", n)
	}
}

// [A14] An API that adhered to plans in an environment stays in plans mode
// there, whoever writes the deployment.
func TestAnAdheredAPIStaysInPlansMode(t *testing.T) {
	f := newPlanFixture(t)
	dep := f.id(`INSERT INTO api_deployments (api_definition_id, environment_id) VALUES ($1, $2) RETURNING id`, f.api, f.hml)
	if m := f.str(`SELECT auth_mode FROM api_deployments WHERE id = $1`, dep); m != "legacy" {
		t.Fatalf("mode %s", m)
	}
	f.exec(`UPDATE api_deployments SET auth_mode = 'plans' WHERE id = $1`, dep)
	f.exec(`INSERT INTO api_plan_adhesions (api_definition_id, environment_id) VALUES ($1, $2)`, f.api, f.hml)

	f.refused("api_deployments_plans_adhered", `UPDATE api_deployments SET auth_mode = 'legacy' WHERE id = $1`, dep)
	// An earlier writer, unaware of the column, cannot redeploy it as legacy.
	f.exec(`DELETE FROM api_deployments WHERE id = $1`, dep)
	f.refused("api_deployments_plans_adhered", `INSERT INTO api_deployments (api_definition_id, environment_id) VALUES ($1, $2)`, f.api, f.hml)
	// The other environment did not adhere.
	f.exec(`INSERT INTO api_deployments (api_definition_id, environment_id) VALUES ($1, $2)`, f.api, f.prd)
	// Leaving is its own operation.
	f.exec(`DELETE FROM api_plan_adhesions WHERE api_definition_id = $1 AND environment_id = $2`, f.api, f.hml)
	f.exec(`INSERT INTO api_deployments (api_definition_id, environment_id) VALUES ($1, $2)`, f.api, f.hml)
}

// An API with an open plan cannot be deleted; once its plans are closed it
// can, and takes them along.
func TestAnAPIWithAnOpenPlanStays(t *testing.T) {
	f := newPlanFixture(t)
	p := f.plan(f.api, "pro", "api_key", "published")
	a := f.app("app-a", f.person("ana"))
	f.key(f.sub(p, a, f.hml, "accepted"))
	f.refused("plans_open", `DELETE FROM api_definitions WHERE id = $1`, f.api)
	f.refused("plans_open", `DELETE FROM plans WHERE id = $1`, p)

	f.exec(`UPDATE plans SET status = 'closed' WHERE id = $1`, p)
	f.exec(`DELETE FROM api_definitions WHERE id = $1`, f.api)
	if n := f.int(`SELECT (SELECT COUNT(*) FROM plans) + (SELECT COUNT(*) FROM plan_subscriptions) + (SELECT COUNT(*) FROM plan_keys)`); n != 0 {
		t.Fatalf("%d rows left", n)
	}
}

// An archived application is archived for good, and it closes its subscriptions.
func TestAnArchivedApplicationEndsItsSubscriptions(t *testing.T) {
	f := newPlanFixture(t)
	p := f.plan(f.api, "pro", "api_key", "published")
	a := f.app("app-a", f.person("ana"))
	s := f.sub(p, a, f.hml, "accepted")
	f.key(s)
	f.exec(`UPDATE applications SET status = 'archived' WHERE id = $1`, a)
	if st := f.str(`SELECT status FROM plan_subscriptions WHERE id = $1`, s); st != "closed" || f.liveKeys(s) != 0 {
		t.Fatalf("subscription %s, live keys %d", st, f.liveKeys(s))
	}
	f.refused("applications_status_transition", `UPDATE applications SET status = 'active' WHERE id = $1`, a)
	f.refused("plan_subscriptions_application_active", `INSERT INTO plan_subscriptions (api_definition_id, plan_id, application_id, environment_id)
		VALUES ($1, $2, $3, $4)`, f.api, p, a, f.prd)
}
