// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// codes lists the blocker codes, sorted and without repeats.
func codes(bs []AdhesionBlocker) []string {
	out := []string{}
	for _, b := range bs {
		if !slices.Contains(out, b.Code) {
			out = append(out, b.Code)
		}
	}
	slices.Sort(out)
	return out
}

func refusedCodes(t *testing.T, err error) []string {
	t.Helper()
	var refused *AdhesionRefusedError
	if !errors.As(err, &refused) || !errors.Is(err, ErrAdhesionRefused) {
		t.Fatalf("want an adhesion refusal, got %v", err)
	}
	return codes(refused.Blockers)
}

// view is a clean environment: the window accepted, nothing legacy, one
// route of the API's service.
func view(resources map[string]map[string]string) repository.AdhesionView {
	v := repository.AdhesionView{WindowAccepted: true, Resources: map[string]map[string]json.RawMessage{}}
	base := map[string]map[string]string{
		"routes":   {"own": `{"id":"own","uri":"/orders/list","service_id":"svc","labels":{"_fuseone_api":"svc"}}`},
		"services": {"svc": `{"id":"svc","upstream":{"nodes":{"backend:80":1}}}`},
	}
	for kind, byID := range resources {
		for id, value := range byID {
			if base[kind] == nil {
				base[kind] = map[string]string{}
			}
			base[kind][id] = value
		}
	}
	for kind, byID := range base {
		v.Resources[kind] = map[string]json.RawMessage{}
		for id, value := range byID {
			v.Resources[kind][id] = json.RawMessage(value)
		}
	}
	return v
}

func ownRoute(plugins string) map[string]map[string]string {
	return map[string]map[string]string{"routes": {"own": `{"id":"own","uri":"/orders/list","service_id":"svc",` +
		`"labels":{"_fuseone_api":"svc"},"plugins":` + plugins + `}`}}
}

func TestAdhesionAllowsControlsAndRefusesWhatWouldReplaceThePlan(t *testing.T) {
	allowed := []string{
		`{}`,
		`{"limit-count":{"count":5,"time_window":60},"ip-restriction":{"whitelist":["10.0.0.0/8"]}}`,
		`{"cors":{"allow_origins":"https://app.example"},"request-validation":{"header_schema":{}}}`,
		`{"proxy-rewrite":{"regex_uri":["^/orders/(.*)","/$1"],"headers":{"set":{"x-env":"prd"}}}}`,
		`{"response-rewrite":{"headers":{"set":{"x-consumer-username":"shown"}}}}`,
		`{"fault-injection":{"delay":{"duration":1}}}`,
	}
	for _, plugins := range allowed {
		if bs := verifyAdhesion(view(ownRoute(plugins)), "svc", false); len(bs) != 0 {
			t.Errorf("%s: %v", plugins, bs)
		}
	}
	refused := map[string]string{
		`{"key-auth":{}}`:             BlockCompetingAuth,
		`{"forward-auth":{}}`:         BlockCompetingAuth,
		`{"consumer-restriction":{}}`: BlockCompetingAuth,
		`{"proxy-rewrite":{"headers":{"set":{"X-Consumer-Username":"other"}}}}`: BlockIdentityWrite,
		`{"proxy-rewrite":{"headers":{"apikey":"other"}}}`:                      BlockIdentityWrite,
		`{"proxy-rewrite":{"headers":{"remove":["X-Credential-Identifier"]}}}`:  BlockIdentityWrite,
		`{"proxy-rewrite":{"headers":{"add":{"x-consumer-custom-id":"1"}}}}`:    BlockIdentityWrite,
		`{"script":{}}`:              BlockIdentityWrite,
		`{"http-callout":{}}`:        BlockIdentityWrite,
		`{"proxy-cache":{}}`:         BlockSharedCache,
		`{"graphql-proxy-cache":{}}`: BlockSharedCache,
		`{"ai-cache":{}}`:            BlockSharedCache,
		`{"mocking":{}}`:             BlockLocalReply,
		`{"redirect":{"uri":"/x"}}`:  BlockLocalReply,
		`{"public-api":{}}`:          BlockLocalReply,
		`{"ai-proxy":{}}`:            BlockLocalReply,
		`{"fault-injection":{"abort":{"http_status":200}}}`: BlockLocalReply,
	}
	for plugins, want := range refused {
		got := codes(verifyAdhesion(view(ownRoute(plugins)), "svc", false))
		if !slices.Equal(got, []string{want}) {
			t.Errorf("%s: got %v, want %s", plugins, got, want)
		}
	}
}

func TestAdhesionReadsTheEffectiveConfigurationOfTheRoute(t *testing.T) {
	cases := map[string]map[string]map[string]string{
		"service plugins": {"services": {"svc": `{"id":"svc","plugins":{"basic-auth":{}}}`}},
		"plugin config": {
			"routes":         {"own": `{"id":"own","uri":"/orders/list","service_id":"svc","plugin_config_id":"pc","labels":{"_fuseone_api":"svc"}}`},
			"plugin_configs": {"pc": `{"id":"pc","plugins":{"jwt-auth":{}}}`},
		},
		"missing plugin config": {
			"routes": {"own": `{"id":"own","uri":"/orders/list","service_id":"svc","plugin_config_id":"gone","labels":{"_fuseone_api":"svc"}}`},
		},
		"global rule":   {"global_rules": {"g": `{"id":"g","plugins":{"key-auth":{}}}`}},
		"platform flow": {"platform_flows": {"f": `{"id":"f","stage":"pre","plugins":{"openid-connect":{}}}`}},
	}
	for name, resources := range cases {
		got := codes(verifyAdhesion(view(resources), "svc", false))
		if !slices.Equal(got, []string{BlockCompetingAuth}) {
			t.Errorf("%s: %v", name, got)
		}
	}
	// Another API's routes and their plugins are not this route's.
	other := map[string]map[string]string{"routes": {"other": `{"id":"other","uri":"/billing","service_id":"b",` +
		`"labels":{"_fuseone_api":"b"},"plugins":{"key-auth":{}}}`}}
	if bs := verifyAdhesion(view(other), "svc", false); len(bs) != 0 {
		t.Errorf("another API's auth: %v", bs)
	}
	// A blocker names where it was found, never a setting's value.
	bs := verifyAdhesion(view(map[string]map[string]string{"global_rules": {"g": `{"id":"g","plugins":{"key-auth":{"key":"s3cr3t"}}}`}}), "svc", false)
	if len(bs) != 1 || !strings.Contains(bs[0].Resource, "global_rules/g") || strings.Contains(bs[0].Resource, "s3cr3t") {
		t.Errorf("blocker: %+v", bs)
	}
}

func TestAdhesionRefusesLegacyDependenciesAndAnUnacceptedWindow(t *testing.T) {
	v := view(map[string]map[string]string{"consumers": {
		"dev-1": `{"username":"dev-1","labels":{"_fuseone_service":"svc"},"plugins":{"key-auth":{"key":"k"}}}`,
		"other": `{"username":"other","labels":{"_fuseone_service":"billing"}}`,
		"plain": `{"username":"plain"}`,
	}})
	v.WindowAccepted = false
	v.LegacyPortalPlans = 1
	v.OpenSubscriptions = 2
	v.PublishedKeyless = 2
	got := codes(verifyAdhesion(v, "svc", false))
	want := []string{BlockBoundConsumers, BlockKeyless, BlockLegacyPortalPlans, BlockLegacySubscriptions, BlockOfflineWindow}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestANewAPIMustNotSitUnderABroaderRoute(t *testing.T) {
	broader := []string{
		`{"id":"x","uri":"/orders/*"}`,
		`{"id":"x","uris":["/billing","/*"]}`,
		`{"id":"x","uri":"/orders/list","methods":["GET"]}`,
		`{"id":"x","uri":"/orders/*","hosts":["api.example"]}`,
	}
	for _, r := range broader {
		v := view(map[string]map[string]string{"routes": {"x": r}})
		if got := codes(verifyAdhesion(v, "svc", true)); !slices.Equal(got, []string{BlockOverlappingRoute}) {
			t.Errorf("%s: %v", r, got)
		}
		// An API already deployed there is refused as well: the route
		// would serve its calls without its plans.
		if got := codes(verifyAdhesion(v, "svc", false)); !slices.Equal(got, []string{BlockOverlappingRoute}) {
			t.Errorf("%s on a deployed API: %v", r, got)
		}
	}
	apart := []string{
		`{"id":"x","uri":"/billing/*"}`,
		`{"id":"x","uri":"/orders/list/more"}`,
		`{"id":"x","uri":"/orders/*","methods":["DELETE"]}`,
		`{"id":"x","uri":"/orders/*","hosts":["other.example"]}`,
	}
	own := map[string]map[string]string{"routes": {"own": `{"id":"own","uri":"/orders/list","hosts":["api.example"],` +
		`"methods":["GET"],"service_id":"svc","labels":{"_fuseone_api":"svc"}}`}}
	for _, r := range apart {
		v := view(own)
		v.Resources["routes"]["x"] = json.RawMessage(r)
		if bs := verifyAdhesion(v, "svc", true); len(bs) != 0 {
			t.Errorf("%s: %v", r, bs)
		}
	}
}

type adhesionFixture struct {
	t     *testing.T
	ctx   context.Context
	pool  *pgxpool.Pool
	env   uuid.UUID
	admin uuid.UUID
	store *repository.GatewayConfigRepository
	defs  *repository.ApiDefinitionRepository
	deps  *repository.ApiDeploymentRepository
	plans *PlanService
	svc   *ApiDefinitionService
}

func newAdhesionFixture(t *testing.T, accepted bool) *adhesionFixture {
	t.Helper()
	pool, _ := testdb.Pool(t)
	f := &adhesionFixture{t: t, ctx: context.Background(), pool: pool, env: testdb.Env(t, pool, "prd")}
	if err := pool.QueryRow(f.ctx, `SELECT id FROM users WHERE username = 'admin'`).Scan(&f.admin); err != nil {
		t.Fatal(err)
	}
	reg := NewAPISIXClientRegistry(repository.NewEnvironmentRepository(pool), zap.NewNop())
	f.store = repository.NewGatewayConfigRepository(pool)
	reg.SetStore(f.store)
	f.defs = repository.NewApiDefinitionRepository(pool)
	f.deps = repository.NewApiDeploymentRepository(pool)
	f.plans = NewPlanService(repository.NewPlanRepository(pool))
	f.svc = NewApiDefinitionService(f.defs, f.deps, reg, nil, zap.NewNop())
	// As in the gateway API: where an API adhered, an unchecked store is
	// an earlier writer (000074).
	f.store.SetChangeGuard(f.svc.CheckAdheredAPIs)
	if accepted {
		f.must(f.plans.AcceptOfflineWindow(f.ctx, f.admin, f.env, 15*time.Minute))
	}
	return f
}

func (f *adhesionFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *adhesionFixture) api(policies string) *model.ApiDefinition {
	f.t.Helper()
	d := &model.ApiDefinition{Name: "orders", SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft,
		Definition: json.RawMessage(`{"name":"orders","context_path":"/orders","endpoint":{"nodes":{"backend:80":1}},` +
			`"flows":[{"id":"f1","name":"list","entrypoint":{"uri":"/list","methods":["GET"]},"policies":` + policies + `}]}`)}
	f.must(f.defs.Create(f.ctx, d))
	return d
}

func (f *adhesionFixture) scalar(query string, args ...any) int {
	f.t.Helper()
	var n int
	f.must(f.pool.QueryRow(f.ctx, query, args...).Scan(&n))
	return n
}

func (f *adhesionFixture) mode(api uuid.UUID) string {
	f.t.Helper()
	var mode string
	f.must(f.pool.QueryRow(f.ctx, `SELECT auth_mode FROM api_deployments WHERE api_definition_id = $1 AND environment_id = $2`,
		api, f.env).Scan(&mode))
	return mode
}

func (f *adhesionFixture) adhered(api uuid.UUID) bool {
	return f.scalar(`SELECT count(*) FROM api_plan_adhesions WHERE api_definition_id = $1 AND environment_id = $2`, api, f.env) == 1
}

func (f *adhesionFixture) routes() int {
	f.t.Helper()
	list, err := f.store.List(f.ctx, f.env, "routes")
	f.must(err)
	return len(list)
}

func TestTheFirstAdhesionDeploysInPlansModeThenMarks(t *testing.T) {
	f := newAdhesionFixture(t, true)
	api := f.api(`[]`)
	before := f.scalar(`SELECT coalesce((SELECT desired FROM plan_access_generations WHERE environment_id = $1), 0)`, f.env)
	if _, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	if f.mode(api.ID) != model.AuthModePlans || !f.adhered(api.ID) || f.routes() != 1 {
		t.Fatalf("mode %s, adhered %v, %d routes", f.mode(api.ID), f.adhered(api.ID), f.routes())
	}
	if after := f.scalar(`SELECT desired FROM plan_access_generations WHERE environment_id = $1`, f.env); after <= before {
		t.Fatalf("desired generation %d → %d", before, after)
	}
	// Adhering again changes nothing and is not an error.
	if _, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
}

// A redeployment of an adhered API is checked as it writes its routes,
// not as they were bound before: a definition that adds its own
// authentication is refused, and the bound routes stay as they were.
func TestARedeploymentOfAnAdheredAPIIsCheckedAsWritten(t *testing.T) {
	// The publication's own check, with and without the store's guard.
	for _, guarded := range []bool{true, false} {
		t.Run(map[bool]string{true: "guarded store", false: "publication check"}[guarded], func(t *testing.T) {
			redeployWithAuth(t, guarded)
		})
	}
}

func redeployWithAuth(t *testing.T, guarded bool) {
	f := newAdhesionFixture(t, true)
	if !guarded {
		f.store.SetChangeGuard(nil)
	}
	api := f.api(`[]`)
	if _, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	bound := func() string {
		var v string
		f.must(f.pool.QueryRow(f.ctx, `SELECT coalesce(string_agg(value::text, ',' ORDER BY resource_id), '')
			FROM plan_bound_routes WHERE environment_id = $1`, f.env).Scan(&v))
		return v
	}
	before := bound()
	// Edited as the console and the admin API edit it: the published IDs
	// kept, so the redeployment rewrites the same route.
	cur, err := f.defs.GetByID(f.ctx, api.ID)
	f.must(err)
	if !strings.Contains(string(cur.Definition), `"routeId"`) {
		t.Fatalf("the definition kept no published route ID: %s", cur.Definition)
	}
	withAuth := strings.Replace(string(cur.Definition), `"policies": []`,
		`"policies": [{"id": "p1", "name": "key-auth", "enabled": true, "config": {}}]`, 1)
	withAuth = strings.Replace(withAuth, `"policies":[]`,
		`"policies":[{"id":"p1","name":"key-auth","enabled":true,"config":{}}]`, 1)
	if !strings.Contains(withAuth, "key-auth") {
		t.Fatalf("no policies to change in %s", cur.Definition)
	}
	f.must(f.defs.Update(f.ctx, api.ID, api.Name, "", json.RawMessage(withAuth), "draft"))
	_, err = f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin)
	var refused *AdhesionRefusedError
	if !errors.As(err, &refused) || len(refused.Blockers) == 0 || refused.Blockers[0].Code != BlockCompetingAuth {
		t.Fatalf("redeploy with key-auth: %v, want a refusal for %s", err, BlockCompetingAuth)
	}
	if after := bound(); after != before || strings.Contains(after, "key-auth") {
		t.Fatalf("the bound routes changed: %s → %s", before, after)
	}
}

func TestARefusedAdhesionLeavesTheEnvironmentAsItWas(t *testing.T) {
	f := newAdhesionFixture(t, false)
	api := f.api(`[]`)
	_, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin)
	if got := refusedCodes(t, err); !slices.Equal(got, []string{BlockOfflineWindow}) {
		t.Fatalf("codes %v", got)
	}
	if n := f.scalar(`SELECT count(*) FROM api_deployments WHERE api_definition_id = $1`, api.ID); n != 0 || f.adhered(api.ID) || f.routes() != 0 {
		t.Fatalf("%d deployments, adhered %v, %d routes", n, f.adhered(api.ID), f.routes())
	}

	// A deployed legacy API refused keeps its deployment and routes.
	g := newAdhesionFixture(t, true)
	legacy := g.api(`[{"name":"key-auth","enabled":true,"config":{}}]`)
	if _, err := g.svc.Deploy(g.ctx, legacy.ID, g.env, &g.admin); err != nil {
		t.Fatal(err)
	}
	snapshot, err := g.store.Snapshot(g.ctx, g.env)
	g.must(err)
	_, err = g.svc.Adhere(g.ctx, legacy.ID, g.env, &g.admin)
	if got := refusedCodes(t, err); !slices.Equal(got, []string{BlockCompetingAuth}) {
		t.Fatalf("codes %v", got)
	}
	after, err := g.store.Snapshot(g.ctx, g.env)
	g.must(err)
	if g.mode(legacy.ID) != model.AuthModeLegacy || g.adhered(legacy.ID) || after.Revision != snapshot.Revision {
		t.Fatalf("mode %s adhered %v revision %d → %d", g.mode(legacy.ID), g.adhered(legacy.ID), snapshot.Revision, after.Revision)
	}
}

func TestAFailureBeforeTheMarkRollsTheWholeAdhesionBack(t *testing.T) {
	f := newAdhesionFixture(t, true)
	api := f.api(`[]`)
	boom := errors.New("interrupted")
	f.svc.beforeAdhesionMark = func(ctx context.Context) error { return boom }
	if _, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	if n := f.scalar(`SELECT count(*) FROM api_deployments WHERE api_definition_id = $1`, api.ID); n != 0 || f.adhered(api.ID) || f.routes() != 0 {
		t.Fatalf("%d deployments, adhered %v, %d routes", n, f.adhered(api.ID), f.routes())
	}
	f.svc.beforeAdhesionMark = nil
	if _, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
}

func TestAnAdheredAPIIsDeployedOnlyInPlansModeAndChecked(t *testing.T) {
	f := newAdhesionFixture(t, true)
	api := f.api(`[]`)
	if _, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	if f.mode(api.ID) != model.AuthModePlans {
		t.Fatalf("mode %s", f.mode(api.ID))
	}
	snapshot, err := f.store.Snapshot(f.ctx, f.env)
	f.must(err)
	withAuth := json.RawMessage(`{"name":"orders","context_path":"/orders","endpoint":{"nodes":{"backend:80":1}},` +
		`"flows":[{"id":"f1","name":"list","entrypoint":{"uri":"/list","methods":["GET"]},` +
		`"policies":[{"name":"key-auth","enabled":true,"config":{}}]}]}`)
	// The editor's definition, a promotion's snapshot and a rollback all
	// go through the same check.
	_, err = f.svc.DeploySnapshot(f.ctx, api.ID, f.env, &f.admin, withAuth)
	if got := refusedCodes(t, err); !slices.Equal(got, []string{BlockCompetingAuth}) {
		t.Fatalf("snapshot: %v", got)
	}
	err = f.svc.deployPromotion(f.ctx, api.ID, f.env, &f.admin, withAuth, promotionPublication{rollback: true,
		plans: &repository.DeploymentPlans{Mode: model.AuthModePlans,
			Settings: json.RawMessage(`{"key_header":"apikey","upstream_authorization":"reserved","filter":null}`)},
		after: func(context.Context, pgx.Tx, *model.ApiDeployment, *repository.DeploymentPlans) error { return nil }})
	if got := refusedCodes(t, err); !slices.Equal(got, []string{BlockCompetingAuth}) {
		t.Fatalf("rollback: %v", got)
	}
	_, err = f.svc.Update(f.ctx, api.ID, &model.UpdateApiDefinitionRequest{Name: "orders", Definition: withAuth})
	f.must(err)
	_, err = f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin)
	if got := refusedCodes(t, err); !slices.Equal(got, []string{BlockCompetingAuth}) {
		t.Fatalf("editor: %v", got)
	}
	after, err := f.store.Snapshot(f.ctx, f.env)
	f.must(err)
	if after.Revision != snapshot.Revision || f.mode(api.ID) != model.AuthModePlans {
		t.Fatalf("revision %d → %d, mode %s", snapshot.Revision, after.Revision, f.mode(api.ID))
	}
	// A global rule with authentication added later is refused as it is
	// written; the deployment goes on as it was.
	_, err = f.store.Put(f.ctx, f.env, "global_rules", "g", json.RawMessage(`{"id":"g","plugins":{"key-auth":{}}}`))
	if got := refusedCodes(t, err); !slices.Equal(got, []string{BlockCompetingAuth}) {
		t.Fatalf("global rule: %v", got)
	}
	_, err = f.svc.DeploySnapshot(f.ctx, api.ID, f.env, &f.admin, json.RawMessage(`{"name":"orders","context_path":"/orders",`+
		`"endpoint":{"nodes":{"backend:80":1}},"flows":[{"id":"f1","name":"list","entrypoint":{"uri":"/list"},"policies":[]}]}`))
	f.must(err)
}

func TestLegacyDependenciesBlockAdhesionAndCannotReturnAfterIt(t *testing.T) {
	f := newAdhesionFixture(t, true)
	api := f.api(`[]`)
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}
	dep, err := f.deps.GetByAPIAndEnv(f.ctx, api.ID, f.env)
	f.must(err)
	service := *dep.ServiceID
	consumer := json.RawMessage(`{"username":"dev-1","labels":{"_fuseone_service":"` + service + `"}}`)
	_, err = f.store.Put(f.ctx, f.env, "consumers", "dev-1", consumer)
	f.must(err)
	_, err = f.pool.Exec(f.ctx, `INSERT INTO api_plans (api_definition_id, plan_id) VALUES ($1, 'gold')`, api.ID)
	f.must(err)
	_, err = f.pool.Exec(f.ctx, `INSERT INTO subscriptions (consumer_username, api_definition_id, status) VALUES ('ann', $1, 'suspended')`, api.ID)
	f.must(err)
	_, err = f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin)
	want := []string{BlockBoundConsumers, BlockLegacyPortalPlans, BlockLegacySubscriptions}
	if got := refusedCodes(t, err); !slices.Equal(got, want) {
		t.Fatalf("codes %v", got)
	}

	_, err = f.store.Delete(f.ctx, f.env, "consumers", "dev-1")
	f.must(err)
	_, err = f.pool.Exec(f.ctx, `DELETE FROM api_plans WHERE api_definition_id = $1`, api.ID)
	f.must(err)
	_, err = f.pool.Exec(f.ctx, `UPDATE subscriptions SET status = 'revoked' WHERE api_definition_id = $1`, api.ID)
	f.must(err)
	if _, err := f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin); err != nil {
		t.Fatal(err)
	}

	// Whoever writes them (console, portal, import, restore), they stay out.
	if _, err := f.store.Put(f.ctx, f.env, "consumers", "dev-1", consumer); !isConstraint(err, "plan_adhesion_dependencies") {
		t.Fatalf("bound consumer: %v", err)
	}
	if _, err := f.store.Put(f.ctx, f.env, "consumers", "plain", json.RawMessage(`{"username":"plain"}`)); err != nil {
		t.Fatalf("an unbound consumer: %v", err)
	}
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO api_plans (api_definition_id, plan_id) VALUES ($1, 'gold')`, api.ID); !isConstraint(err, "plan_adhesion_dependencies") {
		t.Fatalf("portal plan: %v", err)
	}
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO subscriptions (consumer_username, api_definition_id) VALUES ('bob', $1)`, api.ID); !isConstraint(err, "plan_adhesion_dependencies") {
		t.Fatalf("subscription: %v", err)
	}
	if _, err := f.pool.Exec(f.ctx, `UPDATE subscriptions SET status = 'active' WHERE api_definition_id = $1`, api.ID); !isConstraint(err, "plan_adhesion_dependencies") {
		t.Fatalf("reopened subscription: %v", err)
	}
	if _, err := f.pool.Exec(f.ctx, `UPDATE subscriptions SET notes = 'kept' WHERE api_definition_id = $1`, api.ID); err != nil {
		t.Fatalf("a closed subscription's notes: %v", err)
	}
}

func TestAdheringANewAPIUnderABroaderRouteIsRefused(t *testing.T) {
	f := newAdhesionFixture(t, true)
	_, err := f.store.Put(f.ctx, f.env, "routes", "catch-all", json.RawMessage(`{"id":"catch-all","uri":"/orders/*",`+
		`"upstream":{"nodes":{"legacy:80":1}}}`))
	f.must(err)
	api := f.api(`[]`)
	_, err = f.svc.Adhere(f.ctx, api.ID, f.env, &f.admin)
	if got := refusedCodes(t, err); !slices.Equal(got, []string{BlockOverlappingRoute}) {
		t.Fatalf("codes %v", got)
	}
	if f.routes() != 1 {
		t.Fatalf("%d routes", f.routes())
	}
}

// isConstraint reports whether err is the database's refusal by name.
func isConstraint(err error, name string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.ConstraintName == name
}
