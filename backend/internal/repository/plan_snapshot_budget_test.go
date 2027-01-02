// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository_test

// The budget of a plans snapshot is checked when a write commits, from the
// authoritative rows: its size must be the projector's and the control
// plane's to the byte.

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/protobuf/proto"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/repository"
)

// budgetSizes is what the database measures for env: stored and message.
func (f *planFixture) budgetSizes(env uuid.UUID) (stored, message int64) {
	f.t.Helper()
	if err := f.pool.QueryRow(f.ctx, `SELECT stored, message FROM plan_snapshot_size($1)`, env).Scan(&stored, &message); err != nil {
		f.t.Fatal(err)
	}
	return
}

// largestMessage is the size of the plans message of v with every counter
// at its largest.
func largestMessage(slug string, v repository.PlanVariant) int {
	return proto.Size(&pb.ConfigSnapshot{Revision: math.MaxUint64, Environment: slug, Config: v.JSON,
		Stream: uuid.NewString(), AccessGeneration: math.MaxUint64,
		Lease: &pb.AccessLease{EnvironmentId: uuid.NewString(), ConfigRevision: math.MaxUint64,
			AccessGeneration: math.MaxUint64, IssuedAtUnixMs: math.MinInt64, NotAfterUnixMs: math.MinInt64}})
}

// writeResource stores a generic resource of env as a configuration write
// does, advancing the revision.
func (f *planFixture) writeResource(env uuid.UUID, kind, id, value string) {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`SELECT set_config('fuseone.gateway_writer', 'checked', true)`, nil},
		{`INSERT INTO gateway_config_revisions (environment_id) VALUES ($1) ON CONFLICT DO NOTHING`, []any{env}},
		{`UPDATE gateway_config_revisions SET revision = revision + 1 WHERE environment_id = $1`, []any{env}},
		{`INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
			SELECT $1, $2, $3, $4::jsonb, revision FROM gateway_config_revisions WHERE environment_id = $1
			ON CONFLICT (environment_id, kind, resource_id) DO UPDATE SET value = EXCLUDED.value`, []any{env, kind, id, value}},
	} {
		if _, err := tx.Exec(f.ctx, q.sql, q.args...); err != nil {
			f.t.Fatalf("%s: %v", q.sql, err)
		}
	}
	if err := tx.Commit(f.ctx); err != nil {
		f.t.Fatal(err)
	}
}

// odd holds what JSON escapes differently, or that jsonb prints with
// spaces: quotes, backslashes, controls, <, >, &, U+2028, U+2029, other
// non-ASCII, ", " and ": " inside strings.
const odd = `a \"b\" \\ \n\t\u0001 <x> & \u2028\u2029 é 漢 , : {} [] \"`

func TestTheSnapshotBudgetMeasuresWhatTheProjectorStores(t *testing.T) {
	f := newPlanFixture(t)
	f.acceptWindow(f.hml)
	owner := f.person("ana")
	idle := f.person("bia")
	gold := f.plan(f.api, "gold", "api_key", "published")
	old := f.plan(f.api, "old", "api_key", "published")
	open := f.plan(f.api, "open", "keyless", "published")
	f.plan(f.api, "shut", "api_key", "closed")
	f.exec(`INSERT INTO plan_revisions (plan_id, revision, security, body, body_hash)
		SELECT id, latest_revision + 1, 'api_key', $2::jsonb, repeat('b', 64) FROM plans WHERE id = $1`,
		gold, fmt.Sprintf(`{"filter": {"all": [{"path": "/x", "note": "%s"}]}, "flows": [{"name": "%s", "n": 1.50, "t": true}]}`, odd, odd))
	f.exec(`INSERT INTO api_plan_settings (api_definition_id, key_header, upstream_authorization, filter)
		VALUES ($1, 'x-key', 'passthrough', $2::jsonb)`, f.api, fmt.Sprintf(`{"any": ["%s", 12345678901234567890, null]}`, odd))
	f.deployPlans(f.api, f.hml, gold, old, open)

	f.writeResource(f.hml, "routes", "plain", fmt.Sprintf(`{"id": "plain", "uri": "/p", "desc": "%s", "n": [1, 2.5, -3e2]}`, odd))
	f.writeResource(f.hml, "consumers", "c1", `{"username": "c1", "plugins": {}}`)
	f.writeResource(f.hml, "global_rules", "g1", `{"id": "g1", "plugins": {"cors": {"allow_origins": "<all>"}}}`)
	f.writeResource(f.hml, "lists", "l1", `{"id": "l1", "items": ["a", "b", "c"]}`)

	rng := rand.New(rand.NewPCG(7, 9))
	for i := range 24 {
		app := f.app(fmt.Sprintf("app-%d", i), owner)
		plan := []uuid.UUID{gold, old}[i%2]
		sub := f.sub(plan, app, f.hml, "accepted")
		// Times with every fraction shape: none, trailing zeros, six digits.
		frac := []int{0, 100000, 120000, 123400, 123450, 123456, rng.IntN(1000000)}[i%7]
		f.exec(`UPDATE plan_subscriptions SET starts_at = date_trunc('second', NOW()) + interval '1 day' + $2 * interval '1 microsecond',
			ends_at = CASE WHEN $3 THEN date_trunc('second', NOW()) + interval '3 days' + $4 * interval '1 microsecond' END
			WHERE id = $1`, sub, frac, i%2 == 0, rng.IntN(1000000))
		for range i % 4 {
			f.key(sub)
		}
	}
	f.exec(`UPDATE plans SET status = 'deprecated' WHERE id = $1`, old)
	// A key replaced with grace, a revoked one, one whose interval keeps
	// less than a millisecond, a paused subscription, an archived
	// application, a disabled owner.
	sub := f.sub(gold, f.app("rotating", owner), f.hml, "accepted")
	first := f.key(sub)
	second := f.key(sub)
	f.exec(`UPDATE plan_keys SET replaced_by = $2, grace_until = NOW() + interval '2 hours 0.5 seconds' WHERE id = $1`, first, second)
	f.exec(`UPDATE plan_keys SET revoked_at = NOW(), revoked_reason = 'x' WHERE id = $1`, f.key(sub))
	tight := f.sub(gold, f.app("tight", owner), f.hml, "accepted")
	f.exec(`UPDATE plan_subscriptions SET starts_at = date_trunc('milliseconds', NOW()) + interval '1 day 0.0004 seconds',
		ends_at = date_trunc('milliseconds', NOW()) + interval '1 day 0.0009 seconds' WHERE id = $1`, tight)
	f.key(tight)
	// Rounding the start up to its millisecond decides these two.
	for i, end := range []string{"0.0015", "0.0021"} {
		edge := f.sub(gold, f.app(fmt.Sprintf("edge-%d", i), owner), f.hml, "accepted")
		f.exec(`UPDATE plan_subscriptions SET starts_at = date_trunc('milliseconds', NOW()) + interval '1 day 0.0004 seconds',
			ends_at = date_trunc('milliseconds', NOW()) + interval '1 day' + $2::numeric * interval '1 second' WHERE id = $1`, edge, end)
		f.key(edge)
	}
	paused := f.sub(gold, f.app("paused", owner), f.hml, "accepted")
	f.key(paused)
	f.exec(`UPDATE plan_subscriptions SET status = 'paused' WHERE id = $1`, paused)
	archived := f.app("archived", owner)
	f.key(f.sub(gold, archived, f.hml, "accepted"))
	f.exec(`UPDATE applications SET status = 'archived' WHERE id = $1`, archived)
	f.key(f.sub(gold, f.app("idle", idle), f.hml, "accepted"))
	f.exec(`UPDATE users SET is_active = false WHERE id = $1`, idle)

	r := f.repo()
	if _, err := r.Project(f.ctx, f.hml); err != nil {
		t.Fatal(err)
	}
	want, err := repository.PlanSnapshotBytes(f.ctx, f.pool, f.hml)
	if err != nil {
		t.Fatal(err)
	}
	stored, message := f.budgetSizes(f.hml)
	if stored != int64(want) {
		t.Fatalf("the database measures %d bytes stored, the projector %d", stored, want)
	}
	v, err := r.PlanVariant(f.ctx, f.hml)
	if err != nil || !v.Complete {
		t.Fatalf("variant: %v, complete %v", err, v.Complete)
	}
	if got := largestMessage(f.str(`SELECT slug FROM environments WHERE id = $1`, f.hml), v); message != int64(got) {
		t.Fatalf("the database measures a %d-byte message, the control plane %d", message, got)
	}
	// Each write that commits records what it left.
	if got := f.int(`SELECT stored_bytes FROM plan_snapshot_capacity WHERE environment_id = $1`, f.hml); got != stored {
		t.Fatalf("recorded %d, measured %d", got, stored)
	}
}

// A route bound to a plan reaches a plans stream in its bound form: the
// message counts that one.
func TestTheSnapshotBudgetCountsTheBoundFormOfARoute(t *testing.T) {
	f := newPlanFixture(t)
	f.acceptWindow(f.hml)
	gold := f.plan(f.api, "gold", "api_key", "published")
	dep := f.deployPlans(f.api, f.hml, gold)
	binding := fmt.Sprintf(`{"api_id": "%s", "deployment_id": "%s", "deployment_revision": 1}`, f.api, dep)
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`SELECT set_config('fuseone.plan_binding_writer', 'publication', true)`, nil},
		{`INSERT INTO gateway_config_revisions (environment_id) VALUES ($1) ON CONFLICT DO NOTHING`, []any{f.hml}},
		{`UPDATE gateway_config_revisions SET revision = revision + 1 WHERE environment_id = $1`, []any{f.hml}},
		{`INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
			VALUES ($1, 'routes', 'bound', jsonb_build_object('id', 'bound', 'uri', '/o', 'plan_binding', $2::jsonb,
				'plugins', '{"fault-injection": {"abort": {"http_status": 503}}}'::jsonb), 1)`, []any{f.hml, binding}},
		{`INSERT INTO plan_bound_routes (environment_id, resource_id, value, revision)
			VALUES ($1, 'bound', jsonb_build_object('id', 'bound', 'uri', '/o', 'plan_binding', $2::jsonb,
				'service_id', 'orders', 'plugins', jsonb_build_object('proxy-rewrite', jsonb_build_object('uri', $3::text))), 1)`,
			[]any{f.hml, binding, odd + odd + odd}},
	} {
		if _, err := tx.Exec(f.ctx, q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	r := f.repo()
	if _, err := r.Project(f.ctx, f.hml); err != nil {
		t.Fatal(err)
	}
	v, err := r.PlanVariant(f.ctx, f.hml)
	if err != nil || !v.Complete {
		t.Fatalf("variant: %v, complete %v", err, v.Complete)
	}
	_, message := f.budgetSizes(f.hml)
	if got := largestMessage(f.str(`SELECT slug FROM environments WHERE id = $1`, f.hml), v); message != int64(got) {
		t.Fatalf("the database measures a %d-byte message, the control plane %d", message, got)
	}
}

// The database's list of kinds is the backend's.
func TestTheSnapshotBudgetKnowsEveryKind(t *testing.T) {
	f := newPlanFixture(t)
	var kinds []string
	if err := f.pool.QueryRow(f.ctx, `SELECT plan_snapshot_kinds()`).Scan(&kinds); err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(repository.ConfigKinds), repository.GatewayOnlyKinds...)
	if !slices.Equal(kinds, want) {
		t.Fatalf("database %v, backend %v", kinds, want)
	}
}

const budget = 32 << 20

// pad sets a list of env to n bytes of padding, in one configuration write.
func (f *planFixture) pad(env uuid.UUID, n int) error {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`SELECT set_config('fuseone.gateway_writer', 'checked', true)`, nil},
		{`INSERT INTO gateway_config_revisions (environment_id) VALUES ($1) ON CONFLICT DO NOTHING`, []any{env}},
		{`UPDATE gateway_config_revisions SET revision = revision + 1 WHERE environment_id = $1`, []any{env}},
		{`INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
			SELECT $1, 'lists', 'pad', jsonb_build_object('id', 'pad', 'items', jsonb_build_array(repeat('a', $2))), revision
			FROM gateway_config_revisions WHERE environment_id = $1
			ON CONFLICT (environment_id, kind, resource_id) DO UPDATE SET value = EXCLUDED.value`, []any{env, n}},
	} {
		if _, err := tx.Exec(f.ctx, q.sql, q.args...); err != nil {
			return err
		}
	}
	return tx.Commit(f.ctx)
}

// overBudget wants err to be the refusal of the budget.
func overBudget(t *testing.T, err error) {
	t.Helper()
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.ConstraintName != "plan_snapshot_budget" || pg.Code != "23514" {
		t.Fatalf("want the budget's refusal, got %v", err)
	}
}

// budgetEnv is env with one keyed subscription holding a key and its
// message padded to exactly the budget, less slack bytes.
func (f *planFixture) budgetEnv(slack int) (sub uuid.UUID) {
	f.t.Helper()
	f.acceptWindow(f.hml)
	gold := f.plan(f.api, "gold", "api_key", "published")
	f.deployPlans(f.api, f.hml, gold)
	sub = f.sub(gold, f.app("app", f.person("ana")), f.hml, "accepted")
	f.key(sub)
	if err := f.pad(f.hml, 1000); err != nil {
		f.t.Fatal(err)
	}
	// Twice: the length of the configuration's own length moves once.
	n := 1000
	for _, short := range []int{100, 0} {
		_, m := f.budgetSizes(f.hml)
		n += budget - int(m) - slack - short
		if err := f.pad(f.hml, n); err != nil {
			f.t.Fatal(err)
		}
	}
	if _, m := f.budgetSizes(f.hml); m != int64(budget-slack) {
		f.t.Fatalf("padded to %d", m)
	}
	return sub
}

// [A20] An owner's reactivation brings back its keys: it is measured, and
// refused only when they no longer fit.
func TestAnOwnersReactivationIsMeasured(t *testing.T) {
	f := newPlanFixture(t)
	sub := f.budgetEnv(0)
	var owner uuid.UUID
	if err := f.pool.QueryRow(f.ctx, `SELECT a.owner_id FROM plan_subscriptions s
		JOIN applications a ON a.id = s.application_id WHERE s.id = $1`, sub).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE users SET is_active = FALSE WHERE id = $1`, owner)
	f.exec(`UPDATE users SET is_active = TRUE WHERE id = $1`, owner)
	f.exec(`UPDATE users SET is_active = FALSE WHERE id = $1`, owner)
	// Fill what the suspension freed; the message is then at the budget.
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT length(value -> 'items' ->> 0) FROM gateway_resources
		WHERE environment_id = $1 AND kind = 'lists' AND resource_id = 'pad'`, f.hml).Scan(&n); err != nil {
		t.Fatal(err)
	}
	_, m := f.budgetSizes(f.hml)
	if err := f.pad(f.hml, n+budget-int(m)); err != nil {
		t.Fatal(err)
	}
	if _, m := f.budgetSizes(f.hml); m != budget {
		t.Fatalf("padded to %d", m)
	}
	_, err := f.pool.Exec(f.ctx, `UPDATE users SET is_active = TRUE WHERE id = $1`, owner)
	overBudget(t, err)
}

// [A20] The budget is inclusive, to the byte, and counts the message: a
// stored snapshot within it whose message is not is refused.
func TestTheSnapshotBudgetIsExactToTheByte(t *testing.T) {
	f := newPlanFixture(t)
	f.budgetEnv(1)
	n := f.int(`SELECT length(value -> 'items' ->> 0) FROM gateway_resources WHERE environment_id = $1 AND resource_id = 'pad'`, f.hml)
	if err := f.pad(f.hml, int(n)+1); err != nil {
		t.Fatalf("exactly the budget: %v", err)
	}
	if _, m := f.budgetSizes(f.hml); m != budget {
		t.Fatalf("at %d", m)
	}
	rev := f.configRevision(f.hml)
	err := f.pad(f.hml, int(n)+2)
	overBudget(t, err)
	if _, m := f.budgetSizes(f.hml); m != budget {
		t.Fatalf("after the refusal: message %d", m)
	}
	if f.configRevision(f.hml) != rev {
		t.Fatal("a refused write took a revision")
	}
	// The refused byte was over in the message alone: stored, it fit.
	if s, _ := f.budgetSizes(f.hml); s+1 > budget {
		t.Fatalf("stored %d", s)
	}
}

// [A20] A key past the budget is refused with nothing of it kept; the
// revocation of another goes through, and so does the projection.
func TestAKeyPastTheBudgetIsRefusedAndARevocationIsNot(t *testing.T) {
	f := newPlanFixture(t)
	sub := f.budgetEnv(50)
	desired := f.desired(f.hml)
	keys := f.liveKeys(sub)
	_, err := f.pool.Exec(f.ctx, `INSERT INTO plan_keys (subscription_id, verifier, hint)
		VALUES ($1, 'sha256:v1:' || repeat('0', 64), 'abcd')`, sub)
	overBudget(t, err)
	if f.desired(f.hml) != desired || f.liveKeys(sub) != keys {
		t.Fatal("a refused key left a trace")
	}
	f.exec(`UPDATE plan_keys SET revoked_at = NOW(), revoked_reason = 'x' WHERE subscription_id = $1`, sub)
	if _, err := f.repo().Project(f.ctx, f.hml); err != nil {
		t.Fatal(err)
	}
}

// A snapshot over the budget (written past the check, as a release without
// it could) shrinks with every write that does not grow it; none grows it.
func TestAnEnvironmentOverTheBudgetOnlyShrinks(t *testing.T) {
	f := newPlanFixture(t)
	sub := f.budgetEnv(0)
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	for _, q := range []string{
		`SELECT set_config('fuseone.plan_projection', 'on', true)`,
		`INSERT INTO plan_keys (subscription_id, verifier, hint) VALUES ('` + sub.String() + `', 'sha256:v1:' || repeat('1', 64), 'abcd')`,
	} {
		if _, err := tx.Exec(f.ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	// Growing again: refused.
	_, err = f.pool.Exec(f.ctx, `INSERT INTO plan_keys (subscription_id, verifier, hint)
		VALUES ($1, 'sha256:v1:' || repeat('2', 64), 'abcd')`, sub)
	overBudget(t, err)
	// A revocation, a pause, a closing: never.
	f.exec(`UPDATE plan_keys SET revoked_at = NOW(), revoked_reason = 'x'
		WHERE id = (SELECT id FROM plan_keys WHERE subscription_id = $1 AND revoked_at IS NULL LIMIT 1)`, sub)
	f.exec(`UPDATE plan_subscriptions SET status = 'paused' WHERE id = $1`, sub)
	f.exec(`UPDATE plan_subscriptions SET status = 'closed', closed_at = NOW() WHERE id = $1`, sub)
	if s, m := f.budgetSizes(f.hml); m > budget {
		t.Fatalf("still over: stored %d, message %d", s, m)
	}
}

// [A20] Two writes that each fit, and not both: whatever their order, one
// is refused.
func TestTwoWritesNeverShareTheSameSlack(t *testing.T) {
	f := newPlanFixture(t)
	sub := f.budgetEnv(300)
	begin := func() pgx.Tx {
		tx, err := f.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(f.ctx) })
		return tx
	}
	// A key (an access change) and a route (a configuration change), each
	// about 200 bytes: they take different locks until they commit.
	key, route := begin(), begin()
	if _, err := key.Exec(f.ctx, `INSERT INTO plan_keys (subscription_id, verifier, hint)
		VALUES ($1, 'sha256:v1:' || repeat('3', 64), 'abcd')`, sub); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`SELECT set_config('fuseone.gateway_writer', 'checked', true)`, nil},
		{`UPDATE gateway_config_revisions SET revision = revision + 1 WHERE environment_id = $1`, []any{f.hml}},
		{`INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
			VALUES ($1, 'lists', 'more', jsonb_build_object('id', 'more', 'items', jsonb_build_array(repeat('b', 170))), 1)`, []any{f.hml}},
	} {
		if _, err := route.Exec(f.ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	errs := make(chan error, 2)
	go func() { errs <- key.Commit(f.ctx) }()
	go func() { errs <- route.Commit(f.ctx) }()
	first, second := <-errs, <-errs
	if (first == nil) == (second == nil) {
		t.Fatalf("both fit or neither: %v, %v", first, second)
	}
	if first == nil {
		first = second
	}
	overBudget(t, first)
	if _, m := f.budgetSizes(f.hml); m > budget {
		t.Fatalf("over the budget: %d", m)
	}
}

// The cost of the budget's check at n subscriptions with a key each
// (FUSEONE_BUDGET_COST=n): the measure alone, and a key's issuance and
// revocation, each committed with its check.
func TestMeasureTheSnapshotBudgetCost(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("FUSEONE_BUDGET_COST"))
	if n <= 0 {
		t.Skip("set FUSEONE_BUDGET_COST to the number of subscriptions")
	}
	f := newPlanFixture(t)
	f.acceptWindow(f.hml)
	owner := f.person("ana")
	gold := f.plan(f.api, "gold", "api_key", "published")
	f.deployPlans(f.api, f.hml, gold)
	step := func(what, sql string, args ...any) {
		start := time.Now()
		f.exec(sql, args...)
		t.Logf("%s: %v", what, time.Since(start))
	}
	step("applications", `INSERT INTO applications (slug, name, owner_id) SELECT 'app-' || i, 'app-' || i, $1 FROM generate_series(1, $2) i`, owner, n)
	step("subscriptions", `INSERT INTO plan_subscriptions (api_definition_id, plan_id, application_id, environment_id)
		SELECT $1, $2, a.id, $3 FROM applications a WHERE a.slug LIKE 'app-%'`, f.api, gold, f.hml)
	step("accepted", `UPDATE plan_subscriptions SET status = 'accepted' WHERE plan_id = $1`, gold)
	step("keys", `INSERT INTO plan_keys (subscription_id, verifier, hint)
		SELECT id, 'sha256:v1:' || encode(sha256(convert_to(id::text, 'UTF8')), 'hex'), 'abcd' FROM plan_subscriptions WHERE plan_id = $1`, gold)
	f.exec(`ANALYZE`)
	s, m := f.budgetSizes(f.hml)
	t.Logf("%d subscriptions: stored %d B, message %d B", n, s, m)

	timed := func(what string, rounds int, fn func(i int)) {
		var all []time.Duration
		for i := range rounds {
			start := time.Now()
			fn(i)
			all = append(all, time.Since(start))
		}
		slices.Sort(all)
		t.Logf("%s: median %v, max %v (%d rounds)", what, all[len(all)/2], all[len(all)-1], rounds)
	}
	timed("measure", 10, func(int) { f.budgetSizes(f.hml) })
	if os.Getenv("FUSEONE_BUDGET_EXPLAIN") != "" {
		// The measure's inner plan, in the server's log.
		conn, err := f.pool.Acquire(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{`LOAD 'auto_explain'`, `SET auto_explain.log_min_duration = 0`,
			`SET auto_explain.log_analyze = on`, `SET auto_explain.log_nested_statements = on`,
			`SELECT * FROM plan_snapshot_size('` + f.hml.String() + `')`, `RESET ALL`} {
			if _, err := conn.Exec(f.ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		conn.Release()
	}
	subs := f.pool
	var ids []uuid.UUID
	rows, err := subs.Query(f.ctx, `SELECT id FROM plan_subscriptions WHERE plan_id = $1 LIMIT 20`, gold)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	var keys []uuid.UUID
	timed("key issued, with its check", len(ids), func(i int) { keys = append(keys, f.key(ids[i])) })
	timed("key revoked, with its check", len(keys), func(i int) {
		f.exec(`UPDATE plan_keys SET revoked_at = NOW(), revoked_reason = 'x' WHERE id = $1`, keys[i])
	})
	timed("key issued, without the check", 10, func(i int) {
		tx, err := f.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx) //nolint:errcheck
		if _, err := tx.Exec(f.ctx, `SET CONSTRAINTS ALL DEFERRED`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(f.ctx, `SELECT set_config('fuseone.plan_projection', 'on', true)`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(f.ctx, `INSERT INTO plan_keys (subscription_id, verifier, hint)
			VALUES ($1, 'sha256:v1:' || encode(sha256(convert_to($2, 'UTF8')), 'hex'), 'abcd')`, ids[i], uuid.NewString()); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
	})
}
