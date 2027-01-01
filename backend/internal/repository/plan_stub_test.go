// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository_test

// What every reader but a plans stream gets of a bound route (P1b-4c),
// the projector's bounded wait, and the cost of a full variant.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/repository"
)

func stubOf(t *testing.T, route, service string) map[string]any {
	t.Helper()
	var svc json.RawMessage
	if service != "" {
		svc = json.RawMessage(service)
	}
	out, err := repository.PlanStub(json.RawMessage(route), svc)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func same(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// The stub matches what the route matches, reaches nothing and answers
// 503 on any gateway, so the route's traffic never falls through to a
// broader route.
func TestAPlanStubMatchesLikeItsRouteAndAnswers503(t *testing.T) {
	route := `{"id":"r1","name":"orders","desc":"d","uri":"/orders/*","uris":["/a","/b"],"methods":["GET"],
		"vars":[["arg_x","==","1"]],"remote_addrs":["10.0.0.0/8"],"remote_addr":"10.1.1.1","priority":7,"status":1,
		"filter_func":"function() return true end","labels":{"_fuseone_api":"svc"},
		"plan_binding":{"api_id":"a","deployment_id":"d","deployment_revision":3},
		"service_id":"svc","upstream":{"nodes":{"backend:80":1}},"upstream_id":"u","plugin_config_id":"pc",
		"plugins":{"proxy-rewrite":{"uri":"/x"}},"script":"x","enable_websocket":true,"timeout":{"connect":1}}`
	s := stubOf(t, route, `{"id":"svc","hosts":["api.example.com"],"upstream":{"nodes":{"backend:80":1}}}`)
	var r map[string]any
	if err := json.Unmarshal([]byte(route), &r); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"id", "name", "desc", "uri", "uris", "methods", "vars", "remote_addrs", "remote_addr",
		"priority", "status", "filter_func", "labels", "plan_binding"} {
		if !same(s[k], r[k]) {
			t.Fatalf("%s: %v, want %v", k, s[k], r[k])
		}
	}
	for _, k := range []string{"service_id", "upstream", "upstream_id", "plugin_config_id", "script", "enable_websocket", "timeout"} {
		if _, ok := s[k]; ok {
			t.Fatalf("stub keeps %s", k)
		}
	}
	if !same(s["hosts"], []string{"api.example.com"}) {
		t.Fatalf("hosts from the service: %v", s["hosts"])
	}
	want := map[string]any{"fault-injection": map[string]any{"abort": map[string]any{"http_status": 503,
		"body": `{"error_msg":"this API needs a gateway that enforces plans"}`}}}
	if !same(s["plugins"], want) {
		t.Fatalf("plugins %v", s["plugins"])
	}

	// The route's own hosts come before its service's.
	if s := stubOf(t, `{"id":"r","uri":"/x","host":"a.example.com","service_id":"svc"}`, `{"hosts":["b.example.com"]}`); s["host"] != "a.example.com" || s["hosts"] != nil {
		t.Fatalf("own host: %v", s)
	}
	if s := stubOf(t, `{"id":"r","uri":"/x","hosts":["a.example.com"],"service_id":"svc"}`, `{"hosts":["b.example.com"]}`); !same(s["hosts"], []string{"a.example.com"}) {
		t.Fatalf("own hosts: %v", s)
	}
	if s := stubOf(t, `{"id":"r","uri":"/x"}`, ""); s["hosts"] != nil || s["host"] != nil {
		t.Fatalf("no hosts: %v", s)
	}
	if _, err := repository.PlanStub(json.RawMessage(`[]`), nil); err == nil {
		t.Fatal("a route that is not an object")
	}
}

// A projection waits a bounded time for an environment's revision: the
// other environments go on meanwhile.
func TestAProjectionWaitsABoundedTimeForTheRevisionLock(t *testing.T) {
	f := newPlanFixture(t)
	f.acceptWindow(f.hml)
	r := f.repo()
	r.SetProjectionLockWait(200 * time.Millisecond)
	if _, err := r.Project(f.ctx, f.hml); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE environments SET plans_offline_window_seconds = 600 WHERE id = $1`, f.hml)
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck
	if _, err := tx.Exec(f.ctx, `SELECT 1 FROM gateway_config_revisions WHERE environment_id = $1 FOR UPDATE`, f.hml); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = r.Project(f.ctx, f.hml)
	if !errors.Is(err, repository.ErrProjectionBusy) || time.Since(start) > 2*time.Second {
		t.Fatalf("locked: %v after %s", err, time.Since(start))
	}
	if err := tx.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Project(f.ctx, f.hml); err != nil {
		t.Fatalf("after the release: %v", err)
	}
}

// The cost of a full variant with its verification: on demand only
// (FUSEONE_VARIANT_COST=subscriptions), its figures are the evidence.
func TestMeasureThePlanVariantCost(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("FUSEONE_VARIANT_COST"))
	if n <= 0 {
		t.Skip("set FUSEONE_VARIANT_COST to the number of subscriptions")
	}
	f := newPlanFixture(t)
	f.acceptWindow(f.hml)
	owner := f.person("ana")
	gold := f.plan(f.api, "gold", "api_key", "published")
	f.deployPlans(f.api, f.hml, gold)
	f.exec(`INSERT INTO applications (slug, name, owner_id) SELECT 'app-' || i, 'app-' || i, $1 FROM generate_series(1, $2) i`, owner, n)
	f.exec(`INSERT INTO plan_subscriptions (api_definition_id, plan_id, application_id, environment_id)
		SELECT $1, $2, a.id, $3 FROM applications a WHERE a.slug LIKE 'app-%'`, f.api, gold, f.hml)
	f.exec(`UPDATE plan_subscriptions SET status = 'accepted' WHERE plan_id = $1`, gold)
	f.exec(`INSERT INTO plan_keys (subscription_id, verifier, hint)
		SELECT id, 'sha256:v1:' || encode(sha256(convert_to(id::text, 'UTF8')), 'hex'), 'abcd' FROM plan_subscriptions WHERE plan_id = $1`, gold)
	f.exec(`INSERT INTO gateway_config_revisions (environment_id) VALUES ($1) ON CONFLICT DO NOTHING`, f.hml)
	// Half the routes are the API's, bound: a stub stored and the route
	// apart, as a publication writes them.
	routes := n / 10
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck
	for _, w := range []struct {
		q    string
		args []any
	}{
		{`SELECT set_config('fuseone.plan_binding_writer', 'publication', true)`, nil},
		{
			`INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
		SELECT $1, 'routes', 'r' || i, CASE WHEN i % 2 = 0 THEN jsonb_build_object('id', 'r' || i, 'uri', '/r' || i,
			'plan_binding', b.binding, 'plugins', '{"fault-injection":{"abort":{"http_status":503}}}'::jsonb)
			ELSE jsonb_build_object('id', 'r' || i, 'uri', '/r' || i, 'upstream',
			jsonb_build_object('nodes', jsonb_build_object('backend:80', 1))) END, 1
		FROM generate_series(1, $2) i, (SELECT jsonb_build_object('api_id', api_definition_id, 'deployment_id', id,
			'deployment_revision', revision) AS binding FROM api_deployments WHERE environment_id = $1) b`, []any{f.hml, routes}},
		{`INSERT INTO plan_bound_routes (environment_id, resource_id, value, revision)
		SELECT $1, resource_id, (value - 'plugins') || jsonb_build_object('service_id', 'svc', 'plugins', '{}'::jsonb), 1
		FROM gateway_resources WHERE environment_id = $1 AND kind = 'routes' AND value ? 'plan_binding'`, []any{f.hml}},
	} {
		if _, err := tx.Exec(f.ctx, w.q, w.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	streams, _ := strconv.Atoi(os.Getenv("FUSEONE_VARIANT_STREAMS"))
	streams = max(streams, 1)
	r := f.repo()
	start := time.Now()
	if _, err := r.Project(f.ctx, f.hml); err != nil {
		t.Fatal(err)
	}
	projected := time.Since(start)

	blocks := func() (hit, read int64) {
		if err := f.pool.QueryRow(f.ctx, `SELECT blks_hit, blks_read FROM pg_stat_database WHERE datname = current_database()`).
			Scan(&hit, &read); err != nil {
			t.Fatal(err)
		}
		return
	}
	const rounds = 5
	var total time.Duration
	var size int
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	hit0, read0 := blocks()
	for range rounds {
		// Every stream of the environment reads its own variant at once,
		// as on a notice: the round lasts as long as the slowest.
		start := time.Now()
		errs := make(chan error, streams)
		sizes := make(chan int, streams)
		for range streams {
			go func() {
				v, err := r.PlanVariant(f.ctx, f.hml)
				if err == nil && !v.Complete {
					err = errors.New("variant not complete")
				}
				sizes <- len(v.JSON)
				errs <- err
			}()
		}
		for range streams {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
			size = <-sizes
		}
		total += time.Since(start)
	}
	runtime.ReadMemStats(&after)
	time.Sleep(600 * time.Millisecond) // statistics are flushed at most every 500 ms
	hit1, read1 := blocks()
	fmt.Printf("variant cost: subscriptions=%d routes=%d (half bound) streams=%d projection=%s round=%s bytes=%d allocated=%dKiB/round blocks_hit=%d/round blocks_read=%d/round\n",
		n, routes, streams, projected.Round(time.Millisecond), (total / rounds).Round(time.Millisecond), size,
		(after.TotalAlloc-before.TotalAlloc)/rounds/1024, (hit1-hit0)/rounds, (read1-read0)/rounds)
}
