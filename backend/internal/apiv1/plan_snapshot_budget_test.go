// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/service"
)

// padTo writes a list to x's environment so that its plans message is
// budget less slack bytes.
func padTo(t *testing.T, x *exchange, slack int) {
	t.Helper()
	ctx := context.Background()
	pad := func(n int) {
		tx, err := x.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`SELECT set_config('fuseone.gateway_writer', 'checked', true)`, nil},
			{`INSERT INTO gateway_config_revisions (environment_id) VALUES ($1) ON CONFLICT DO NOTHING`, []any{x.env}},
			{`UPDATE gateway_config_revisions SET revision = revision + 1 WHERE environment_id = $1`, []any{x.env}},
			{`INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
				SELECT $1, 'lists', 'pad', jsonb_build_object('id', 'pad', 'items', jsonb_build_array(repeat('a', $2::int))), revision
				FROM gateway_config_revisions WHERE environment_id = $1
				ON CONFLICT (environment_id, kind, resource_id) DO UPDATE SET value = EXCLUDED.value`, []any{x.env, n}},
		} {
			if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
				t.Fatalf("%s: %v", q.sql, err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	message := func() int {
		var m int
		if err := x.pool.QueryRow(ctx, `SELECT message FROM plan_snapshot_size($1)`, x.env).Scan(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	n := 1000
	pad(n)
	for _, short := range []int{100, 0} {
		n += repository.PlanSnapshotBudget - message() - slack - short
		pad(n)
	}
	if m := message(); m != repository.PlanSnapshotBudget-slack {
		t.Fatalf("padded to %d", m)
	}
}

// [A20] A write that would take the environment's plans snapshot past its
// budget is a conflict with what the environment holds: 409 and
// PLAN_SNAPSHOT_TOO_LARGE, with nothing kept and no key handed out. The
// keys already issued keep working and a revocation goes through.
func TestAWritePastThePlansBudgetIsAConflict(t *testing.T) {
	x := newExchange(t)
	adminID, admin := x.user("admin", "*")
	env := x.env.String()
	ctx := context.Background()
	api, plan, app := published(t, x, admin, "budget")
	envs := repository.NewEnvironmentRepository(x.pool)
	registry := service.NewAPISIXClientRegistry(envs, zap.NewNop())
	registry.SetStore(repository.NewGatewayConfigRepository(x.pool))
	svc := service.NewApiDefinitionService(repository.NewApiDefinitionRepository(x.pool),
		repository.NewApiDeploymentRepository(x.pool), registry, nil, zap.NewNop())
	if err := service.NewPlanService(repository.NewPlanRepository(x.pool)).AcceptOfflineWindow(ctx, adminID, x.env, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Adhere(ctx, uuid.MustParse(api), x.env, &adminID); err != nil {
		t.Fatal(err)
	}
	sub := x.call("POST", "/plan-subscriptions", admin, env, map[string]any{"plan_id": plan, "application_id": app}, 201)
	path := "/plan-subscriptions/" + sub.data(t)["id"].(string)
	e := etagOf(t, x.callWith("POST", path+"/approve", admin, env, match(etagOf(t, sub)), nil, 200))
	issued := x.callWith("POST", path+"/keys", admin, env, match(e), map[string]any{}, 201)
	e = issued.header.Get("ETag")
	first := issued.data(t)["key"].(map[string]any)["id"].(string)

	padTo(t, x, 100)
	var keys int
	count := func() int {
		if err := x.pool.QueryRow(ctx, `SELECT count(*) FROM plan_keys WHERE subscription_id = $1`,
			sub.data(t)["id"]).Scan(&keys); err != nil {
			t.Fatal(err)
		}
		return keys
	}
	before := count()
	r := x.callWith("POST", path+"/keys", admin, env, match(e), map[string]any{"rotate": true}, 409)
	if errorCode(t, r) != repository.PlanSnapshotTooLargeCode || strings.Contains(string(r.body), "fo_pk_") {
		t.Fatalf("%s", r.body)
	}
	if count() != before {
		t.Fatal("a refused key was kept")
	}
	// A configuration write past it too.
	r = x.call("PUT", "/gateway/consumers/big", admin, env, map[string]any{"username": "big",
		"desc": strings.Repeat("b", 200)}, 409)
	if errorCode(t, r) != repository.PlanSnapshotTooLargeCode {
		t.Fatalf("%s", r.body)
	}
	// What shrinks it is never refused.
	x.call("POST", "/plan-keys/"+first+"/revoke", admin, env, map[string]any{"reason": "budget"}, 200)

	// The adhesion state shows the measure: near the budget, a warning.
	st := x.call("GET", "/apis/"+api+"/adhesion", admin, env, nil, 200).data(t)
	snap := st["environment"].(map[string]any)["plans_snapshot"].(map[string]any)
	if snap["level"] != repository.CapacityWarning || snap["reason"] != "message" ||
		snap["budget_bytes"] != float64(repository.PlanSnapshotBudget) || snap["free_bytes"].(float64) < 100 {
		t.Fatalf("plans_snapshot %v", snap)
	}
}
