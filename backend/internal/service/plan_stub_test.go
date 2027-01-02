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

	"github.com/fuseone/api-gateway/internal/repository"
)

// boundRoutes are the stored routes (what every reader but a plans stream
// sees) bound to api.
func (f *adhesionFixture) boundRoutes(api uuid.UUID) map[string]json.RawMessage {
	f.t.Helper()
	out := map[string]json.RawMessage{}
	for id, r := range f.storedRoutes("") {
		if b := binding(f.t, r); b != nil && b["api_id"] == api.String() {
			out[id] = r
		}
	}
	return out
}

// realRoutes are the routes a plans stream gets in their place.
func (f *adhesionFixture) realRoutes() map[string]json.RawMessage {
	f.t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT resource_id, value FROM plan_bound_routes WHERE environment_id = $1`, f.env)
	f.must(err)
	defer rows.Close()
	out := map[string]json.RawMessage{}
	for rows.Next() {
		var id string
		var v json.RawMessage
		f.must(rows.Scan(&id, &v))
		out[id] = v
	}
	f.must(rows.Err())
	return out
}

func fields(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func routesOf(t *testing.T, snapshot json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var all map[string][]json.RawMessage
	if err := json.Unmarshal(snapshot, &all); err != nil {
		t.Fatal(err)
	}
	out := map[string]json.RawMessage{}
	for _, r := range all["routes"] {
		out[fields(t, r)["id"].(string)] = r
	}
	return out
}

// What a control plane or gateway that knows nothing of plans reads of an
// adhered API's route blocks its calls; the route itself reaches only the
// streams that enforce plans.
func TestAnAdheredAPIsRoutesAreStoredBlockedForGatewaysWithoutPlans(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	d := f.adhere(api)
	stubs := f.boundRoutes(api.ID)
	real := f.realRoutes()
	if len(stubs) != 1 || !slices.Equal(keysOf(stubs), keysOf(real)) {
		t.Fatalf("stored %v, real %v", keysOf(stubs), keysOf(real))
	}
	for id, stub := range stubs {
		s, r := fields(t, stub), fields(t, real[id])
		for _, open := range []string{"service_id", "upstream", "upstream_id", "plugin_config_id", "script"} {
			if _, ok := s[open]; ok {
				t.Fatalf("stub %s keeps %s: %s", id, open, stub)
			}
		}
		if strings.Contains(string(stub), "backend:80") {
			t.Fatalf("stub %s reaches the backend: %s", id, stub)
		}
		plugins, _ := s["plugins"].(map[string]any)
		abort, _ := plugins["fault-injection"].(map[string]any)["abort"].(map[string]any)
		if len(plugins) != 1 || abort["http_status"] != float64(503) {
			t.Fatalf("stub %s plugins %v", id, plugins)
		}
		for _, same := range []string{"uri", "uris", "methods", "priority", "plan_binding", "labels"} {
			if !equalJSON(s[same], r[same]) {
				t.Fatalf("stub %s %s %v, route %v", id, same, s[same], r[same])
			}
		}
		if r["service_id"] != *d.ServiceID || !equalJSON(s["plan_binding"], r["plan_binding"]) || r["plan_binding"] == nil {
			t.Fatalf("real route %s: %s", id, real[id])
		}
	}

	// An earlier control plane serves what the store holds.
	snap, _, err := f.store.SnapshotSince(f.ctx, f.env, -1)
	f.must(err)
	for id, r := range routesOf(t, snap.JSON) {
		if _, bound := stubs[id]; bound && string(r) != string(stubs[id]) && !equalJSON(fields(t, r), fields(t, stubs[id])) {
			t.Fatalf("snapshot route %s: %s", id, r)
		}
		if fields(t, r)["service_id"] == *d.ServiceID {
			t.Fatalf("snapshot route %s reaches the API's service: %s", id, r)
		}
	}
	// A plans stream gets the route.
	v, err := repository.NewPlanRepository(f.pool).PlanVariant(f.ctx, f.env)
	f.must(err)
	got := routesOf(t, v.JSON)
	for id := range stubs {
		if !equalJSON(fields(t, got[id]), fields(t, real[id])) {
			t.Fatalf("variant route %s: %s, want %s", id, got[id], real[id])
		}
	}
	// A redeploy moves both together.
	before := f.revision(api.ID)
	_, err = f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin)
	f.must(err)
	for id, stub := range f.boundRoutes(api.ID) {
		if binding(t, stub)["deployment_revision"] == before || !equalJSON(binding(t, stub), binding(t, f.realRoutes()[id])) {
			t.Fatalf("after the redeploy: stub %s, route %s", stub, f.realRoutes()[id])
		}
	}
}

func equalJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// Only the API's publication writes either form of a bound route.
func TestABoundRouteIsWrittenOnlyByItsPublication(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	f.adhere(api)
	var id string
	var stub json.RawMessage
	for k, v := range f.boundRoutes(api.ID) {
		id, stub = k, v
	}
	real := f.realRoutes()[id]
	owned := func(what string, err error) {
		t.Helper()
		if !isConstraint(err, "plan_binding_owned") {
			t.Fatalf("%s: %v", what, err)
		}
	}
	_, err := f.store.Put(f.ctx, f.env, "routes", id, withValue(t, stub, "desc", "edited"))
	owned("stub edit", err)
	_, err = f.store.Put(f.ctx, f.env, "routes", id, real)
	owned("the real route written as stored", err)
	_, err = f.pool.Exec(f.ctx, `UPDATE plan_bound_routes SET value = value || '{"desc":"x"}' WHERE environment_id = $1`, f.env)
	owned("direct update", err)
	_, err = f.pool.Exec(f.ctx, `DELETE FROM plan_bound_routes WHERE environment_id = $1`, f.env)
	owned("direct delete", err)
	_, err = f.store.Put(f.ctx, f.env, "routes", "other", json.RawMessage(`{"id":"other","uri":"/other","upstream":{"nodes":{"x:80":1}}}`))
	f.must(err)
	_, err = f.pool.Exec(f.ctx, `INSERT INTO plan_bound_routes (environment_id, resource_id, value, revision)
		VALUES ($1, 'other', $2, 1)`, f.env, real)
	owned("direct insert", err)
	if got := f.realRoutes(); len(got) != 1 || !equalJSON(fields(t, got[id]), fields(t, real)) {
		t.Fatalf("real routes after the refusals: %v", got)
	}
}

// publicationWrite runs q as the publication would: the test tampers with
// what only a publication writes.
func (f *adhesionFixture) publicationWrite(q string, args ...any) {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	f.must(err)
	defer tx.Rollback(context.Background()) //nolint:errcheck
	_, err = tx.Exec(f.ctx, `SELECT set_config('fuseone.plan_binding_writer', 'publication', true)`)
	f.must(err)
	_, err = tx.Exec(f.ctx, q, args...)
	f.must(err)
	f.must(tx.Commit(f.ctx))
}

// The variant grants nothing when a bound route's two forms disagree, and
// then carries the stored one.
func TestThePlansVariantNeedsBothFormsOfABoundRoute(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	f.adhere(api)
	plans := repository.NewPlanRepository(f.pool)
	_, err := plans.Project(f.ctx, f.env)
	f.must(err)
	v, err := plans.PlanVariant(f.ctx, f.env)
	f.must(err)
	if !v.Complete {
		t.Fatal("not complete after adhering")
	}
	var id string
	var stub json.RawMessage
	for k, s := range f.boundRoutes(api.ID) {
		id, stub = k, s
	}
	for name, tamper := range map[string]string{
		"another binding": `UPDATE plan_bound_routes SET value = jsonb_set(value, '{plan_binding,deployment_revision}', '999')
			WHERE environment_id = $1`,
		"no real route": `DELETE FROM plan_bound_routes WHERE environment_id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			saved := f.realRoutes()[id]
			f.publicationWrite(tamper, f.env)
			defer f.publicationWrite(`INSERT INTO plan_bound_routes (environment_id, resource_id, value, revision)
				VALUES ($1, $2, $3, 1) ON CONFLICT (environment_id, kind, resource_id) DO UPDATE SET value = EXCLUDED.value`,
				f.env, id, saved)
			v, err := plans.PlanVariant(f.ctx, f.env)
			f.must(err)
			if v.Complete || !equalJSON(fields(t, routesOf(t, v.JSON)[id]), fields(t, stub)) {
				t.Fatalf("complete %v, route %s", v.Complete, routesOf(t, v.JSON)[id])
			}
		})
	}
}

// The adhesion check judges the routes the API's calls go through.
func TestTheAdhesionCheckReadsTheRealRoutes(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	d := f.adhere(api)
	v, err := f.deps.AdhesionView(f.ctx, api.ID, f.env)
	f.must(err)
	for id := range f.boundRoutes(api.ID) {
		if fields(t, v.Resources["routes"][id])["service_id"] != *d.ServiceID {
			t.Fatalf("route %s as checked: %s", id, v.Resources["routes"][id])
		}
	}
}

// statusStreams registers a data plane of the fixture's environment and a
// control plane instance that records its streams.
type statusStreams struct {
	f        *adhesionFixture
	streams  *repository.StreamRepository
	dps      *repository.DataPlaneRepository
	instance uuid.UUID
}

func newStatusStreams(f *adhesionFixture) *statusStreams {
	s := &statusStreams{f: f, streams: repository.NewStreamRepository(f.pool),
		dps: repository.NewDataPlaneRepository(f.pool), instance: uuid.New()}
	f.must(s.streams.RegisterInstance(f.ctx, repository.ControlPlaneInstance{ID: s.instance, Hostname: "cp",
		Capabilities: []string{repository.CapabilityBindingFilter}}))
	return s
}

// open opens a stream of a new data plane named name, announcing caps.
func (s *statusStreams) open(name string, caps ...string) (uuid.UUID, uuid.UUID) {
	s.f.t.Helper()
	dp, err := s.dps.Register(s.f.ctx, s.f.env, name, name+"-serial", time.Now().Add(time.Hour))
	s.f.must(err)
	id := uuid.New()
	s.f.must(s.streams.Open(s.f.ctx, dp.ID, s.f.env, repository.Contact{Stream: id.String(), Addr: name, Version: "1"},
		repository.StreamOpen{ID: id, Instance: s.instance, Capabilities: append([]string{"consumer-service-binding"}, caps...),
			Form: repository.FormEnforcing}))
	return dp.ID, id
}

// serve records that the stream was sent rev and serves it, with a lease
// of lease confirmed (0: none).
func (s *statusStreams) serve(dp, stream uuid.UUID, rev, lease int64) {
	s.f.t.Helper()
	s.f.must(s.streams.Sent(s.f.ctx, stream, rev))
	_, err := s.streams.Report(s.f.ctx, repository.StreamReport{Stream: stream, DataPlane: dp, Environment: s.f.env,
		Instance: s.instance, WithID: true, Applied: repository.Applied{Serving: rev}, Lease: lease})
	s.f.must(err)
}

func (f *adhesionFixture) status(api uuid.UUID) repository.AdhesionStatus {
	f.t.Helper()
	st, err := f.deps.AdhesionStatus(f.ctx, api, f.env)
	f.must(err)
	return st
}

func reasons(st repository.AdhesionStatus) []string {
	out := []string{}
	for _, w := range st.Waiting {
		out = append(out, w.DataPlane+":"+w.Reason)
	}
	slices.Sort(out)
	return out
}

// An adhered API is active only once every gateway serving its
// environment enforces plans and confirmed a lease at or past the revision
// that carries its routes; until then it is in transition.
func TestAnAdheredAPIIsActiveOnlyOnceItsGatewaysConfirmedIt(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	if st := f.status(api.ID); st.State != repository.AdhesionNone {
		t.Fatalf("before adhering: %+v", st)
	}
	f.adhere(api)
	want := func(state string, why ...string) repository.AdhesionStatus {
		t.Helper()
		st := f.status(api.ID)
		slices.Sort(why)
		if st.State != state || !slices.Equal(reasons(st), why) {
			t.Fatalf("status %s %v, want %s %v", st.State, reasons(st), state, why)
		}
		return st
	}
	st := want(repository.AdhesionTransition, ":"+repository.WaitNoServingNode)
	target := st.TargetRevision
	if target <= 0 {
		t.Fatalf("target %d", target)
	}

	s := newStatusStreams(f)
	a, as := s.open("edge-a", repository.CapabilityAPIPlans, repository.CapabilityCacheStartRefuse)
	s.serve(a, as, target-1, target-1)
	want(repository.AdhesionTransition, "edge-a:"+repository.WaitBehindTarget)
	s.serve(a, as, target, 0)
	want(repository.AdhesionTransition, "edge-a:"+repository.WaitNoLease)
	s.serve(a, as, target, target)
	want(repository.AdhesionActive)

	// A gateway that does not enforce plans holds the API back, even
	// serving the revision.
	b, bs := s.open("edge-b")
	s.serve(b, bs, target, 0)
	want(repository.AdhesionTransition, "edge-b:"+repository.WaitLegacyGateway)
	f.must(s.streams.Close(f.ctx, bs))
	want(repository.AdhesionActive)

	// A gateway an earlier control plane serves (no stream recorded).
	c, err := s.dps.Register(f.ctx, f.env, "edge-c", "edge-c-serial", time.Now().Add(time.Hour))
	f.must(err)
	_, err = f.pool.Exec(f.ctx, `UPDATE data_planes SET stream_id = 'elsewhere', last_seen_at = NOW() WHERE id = $1`, c.ID)
	f.must(err)
	want(repository.AdhesionTransition, "edge-c:"+repository.WaitUndeclaredControlPlane)
	_, err = f.pool.Exec(f.ctx, `UPDATE data_planes SET revoked_at = NOW() WHERE id = $1`, c.ID)
	f.must(err)
	want(repository.AdhesionActive)

	// A redeploy moves the target: transition until confirmed again.
	_, err = f.svc.Deploy(f.ctx, api.ID, f.env, &f.admin)
	f.must(err)
	st = want(repository.AdhesionTransition, "edge-a:"+repository.WaitBehindTarget)
	if st.TargetRevision <= target {
		t.Fatalf("target %d after %d", st.TargetRevision, target)
	}
	s.serve(a, as, st.TargetRevision, st.TargetRevision)
	want(repository.AdhesionActive)

	// A stream past its presence serves nothing any more.
	_, err = f.pool.Exec(f.ctx, `UPDATE data_plane_streams SET seen_at = NOW() - interval '1 hour' WHERE stream_id = $1`, as)
	f.must(err)
	want(repository.AdhesionTransition, ":"+repository.WaitNoServingNode)
}

// The stub matches with its service's hosts: they change with the API's
// publication, not by a generic write that would leave the stub behind.
func TestAnAdheredAPIsServiceKeepsTheHostsOfItsStubs(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	d := f.adhere(api)
	svc, ok, err := f.store.Get(f.ctx, f.env, "services", *d.ServiceID)
	f.must(err)
	if !ok {
		t.Fatal("no service")
	}
	_, err = f.store.Put(f.ctx, f.env, "services", *d.ServiceID, withValue(t, svc, "hosts", []string{"new.example.com"}))
	var r *AdhesionRefusedError
	if !errors.As(err, &r) || !slices.Equal(codes(r.Blockers), []string{BlockRouteMatch}) {
		t.Fatalf("hosts: %v", err)
	}
	_, err = f.store.Put(f.ctx, f.env, "services", *d.ServiceID, withValue(t, svc, "desc", "edited"))
	f.must(err)
}

// A generic route that reaches the adhered API's service would serve it
// without plans.
func TestAGenericRouteCannotReachAnAdheredAPIsService(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	d := f.adhere(api)
	_, err := f.store.Put(f.ctx, f.env, "routes", "side", json.RawMessage(`{"id":"side","uri":"/side","service_id":"`+*d.ServiceID+`"}`))
	var r *AdhesionRefusedError
	if !errors.As(err, &r) || !slices.Contains(codes(r.Blockers), BlockUnboundRoute) {
		t.Fatalf("side route: %v", err)
	}
}

// An environment goes with the bound routes of its APIs.
func TestAnEnvironmentGoesWithItsBoundRoutes(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	f.adhere(api)
	if _, err := f.pool.Exec(f.ctx, `DELETE FROM environments WHERE id = $1`, f.env); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM plan_bound_routes`); n != 0 {
		t.Fatalf("%d bound routes left", n)
	}
}
