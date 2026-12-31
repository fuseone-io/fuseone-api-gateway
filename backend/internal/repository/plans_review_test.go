// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository_test

import (
	"testing"
)

// A12. Suspension leaves the subscription accepted. It must not authorize
// issuance until the owner is active again, even for an independent writer.
func TestReviewPlanSuspendedOwnerCannotReceiveAKey(t *testing.T) {
	f := newPlanFixture(t)
	owner := f.person("owner")
	app := f.app("app", owner)
	s := f.sub(f.plan(f.api, "pro", "api_key", "published"), app, f.hml, "accepted")
	f.exec("UPDATE users SET is_active=false WHERE id=$1", owner)
	f.refused("plan_keys_owner_active", `INSERT INTO plan_keys(subscription_id,verifier,hint)
        VALUES ($1,'sha256:v1:'||repeat('a',64),'abcd')`, s)
	f.exec("UPDATE users SET is_active=true WHERE id=$1", owner)
	f.key(s)
}

func TestReviewPlanDisabledOwnerAndIssuanceSerialize(t *testing.T) {
	f := newPlanFixture(t)
	owner := f.person("owner")
	app := f.app("app", owner)
	s := f.sub(f.plan(f.api, "pro", "api_key", "published"), app, f.hml, "accepted")
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if _, err := tx.Exec(f.ctx, `INSERT INTO plan_keys(subscription_id,verifier,hint)
        VALUES ($1,'sha256:v1:'||repeat('a',64),'abcd')`, s); err != nil {
		t.Fatal(err)
	}
	// The owner row must already be locked, before the generation is touched.
	var ownerLocked bool
	if err := f.pool.QueryRow(f.ctx, `SELECT NOT EXISTS(SELECT FROM users WHERE id=$1 FOR UPDATE SKIP LOCKED)`, owner).Scan(&ownerLocked); err != nil {
		t.Fatal(err)
	}
	if !ownerLocked {
		t.Fatal("owner can change while the newly issued key is still invisible")
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.exec("UPDATE users SET is_active=false WHERE id=$1", owner)
	if f.liveKeys(s) != 0 {
		t.Fatal("key survived")
	}
}

func TestReviewPlanDeletingRevisionAuthorKeepsRules(t *testing.T) {
	f := newPlanFixture(t)
	author := f.person("author")
	p := f.plan(f.api, "pro", "api_key", "published")
	f.exec(`INSERT INTO plan_revisions(plan_id,revision,security,body,body_hash,created_by)
        VALUES ($1,2,'api_key','{"flows":[]}',repeat('b',64),$2)`, p, author)
	f.refused("plan_revisions_immutable", "UPDATE plan_revisions SET created_by=NULL WHERE plan_id=$1 AND revision=2", p)
	f.exec("DELETE FROM users WHERE id=$1", author)
	if f.int(`SELECT count(*) FROM plan_revisions WHERE plan_id=$1 AND revision=2 AND created_by IS NULL AND body='{"flows":[]}'`, p) != 1 {
		t.Fatal("missing rules after author deletion")
	}
}

func TestReviewPlanLatestIsARealRevision(t *testing.T) {
	f := newPlanFixture(t)
	p := f.id(`INSERT INTO plans(api_definition_id,slug,security,name) VALUES ($1,'a','api_key','A') RETURNING id`, f.api)
	f.refused("plan_revisions_sequence", "UPDATE plans SET latest_revision=7,status='published' WHERE id=$1", p)
	f.revision(p, "api_key")
	f.revision(p, "api_key")
	f.refused("plan_revisions_sequence", "UPDATE plans SET latest_revision=1 WHERE id=$1", p)
	f.refused("plans_security_fixed", "UPDATE plans SET security='keyless',status='published' WHERE id=$1", p)
	f.exec("UPDATE plans SET status='published' WHERE id=$1", p)
}

func TestReviewPlanRevisionCannotCrossAPIs(t *testing.T) {
	f := newPlanFixture(t)
	other := f.newAPI("customers")
	plan := f.plan(other, "pro", "api_key", "published")
	dep := f.id("INSERT INTO api_deployments(api_definition_id,environment_id) VALUES($1,$2) RETURNING id", f.api, f.hml)
	promo := f.id(`INSERT INTO promotion_requests(api_definition_id,source_env_id,target_env_id,definition_snapshot,requested_by)
        VALUES($1,$2,$3,'{}',(SELECT id FROM users WHERE username='admin')) RETURNING id`, f.api, f.hml, f.prd)
	for _, item := range []struct {
		name, insert string
		args         []any
	}{
		{"deployment", "INSERT INTO api_deployment_plans(api_deployment_id,plan_id,revision) VALUES($1,$2,1)", []any{dep, plan}},
		{"promoted", "INSERT INTO promotion_plan_revisions(promotion_request_id,plan_id,revision,slot) VALUES($1,$2,1,'promoted')", []any{promo, plan}},
		{"target_previous", "INSERT INTO promotion_plan_revisions(promotion_request_id,plan_id,revision,slot) VALUES($1,$2,1,'target_previous')", []any{promo, plan}},
	} {
		t.Run(item.name, func(t *testing.T) {
			if _, err := f.pool.Exec(f.ctx, item.insert, item.args...); err == nil {
				t.Fatal("linked a revision of another API")
			}
		})
	}
	local := f.plan(f.api, "local", "api_key", "published")
	f.exec("INSERT INTO api_deployment_plans(api_deployment_id,plan_id,revision) VALUES($1,$2,1)", dep, local)
	f.exec("INSERT INTO promotion_plan_revisions(promotion_request_id,plan_id,revision,slot) VALUES($1,$2,1,'target_previous')", promo, local)
	if _, err := f.pool.Exec(f.ctx, "UPDATE api_deployments SET api_definition_id=$2 WHERE id=$1", dep, other); err == nil {
		t.Fatal("deployment moved out from under a revision")
	}
}

func TestReviewPlanKeyDeleteInvalidatesProjection(t *testing.T) {
	f := newPlanFixture(t)
	sub := f.sub(f.plan(f.api, "pro", "api_key", "published"), f.app("app", f.person("owner")), f.hml, "accepted")
	key := f.key(sub)
	prev := f.desired(f.hml)
	f.exec("DELETE FROM plan_keys WHERE id=$1", key)
	if f.desired(f.hml) <= prev || f.desired(f.prd) != 0 {
		t.Fatal("removed key left its access generation current")
	}
}

func TestReviewPlanReplacementStaysWithSubscription(t *testing.T) {
	f := newPlanFixture(t)
	p := f.plan(f.api, "pro", "api_key", "published")
	a := f.app("app", f.person("owner"))
	first := f.key(f.sub(p, a, f.hml, "accepted"))
	other := f.key(f.sub(p, a, f.prd, "accepted"))
	for _, k := range []any{first, other} {
		if _, err := f.pool.Exec(f.ctx, "UPDATE plan_keys SET replaced_by=$2, grace_until=now() WHERE id=$1", first, k); err == nil {
			t.Error("replacement not another key of this subscription")
		}
	}
}

func TestReviewPlanAdhesionCannotLeaveALegacyDeployment(t *testing.T) {
	f := newPlanFixture(t)
	f.exec("INSERT INTO api_deployments(api_definition_id,environment_id) VALUES($1,$2)", f.api, f.hml)
	f.refused("api_deployments_plans_adhered", "INSERT INTO api_plan_adhesions(api_definition_id,environment_id) VALUES($1,$2)", f.api, f.hml)
}

func TestReviewPlanOwnerCannotBeReassigned(t *testing.T) {
	f := newPlanFixture(t)
	a := f.app("app", f.person("owner"))
	f.sub(f.plan(f.api, "pro", "api_key", "published"), a, f.hml, "accepted")
	f.refused("applications_owner_fixed", "UPDATE applications SET owner_id=$2 WHERE id=$1", a, f.person("other"))
}
