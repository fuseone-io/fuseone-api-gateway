// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// streamFixture: an environment at revision 5, a data plane in it, and a
// live control plane instance.
type streamFixture struct {
	pool     *pgxpool.Pool
	dps      *DataPlaneRepository
	streams  *StreamRepository
	env      uuid.UUID
	dp       *DataPlane
	instance uuid.UUID
}

func newStreamFixture(t *testing.T) *streamFixture {
	t.Helper()
	pool, _ := testPool(t)
	f := &streamFixture{pool: pool, dps: NewDataPlaneRepository(pool), streams: NewStreamRepository(pool),
		env: newEnv(t, pool, "production"), instance: uuid.New()}
	var err error
	f.dp, err = f.dps.Register(context.Background(), f.env, "edge-1", "01", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	f.setRevision(t, 5)
	f.register(t, f.instance)
	return f
}

func (f *streamFixture) register(t *testing.T, id uuid.UUID) {
	t.Helper()
	if err := f.streams.RegisterInstance(context.Background(), ControlPlaneInstance{ID: id,
		Hostname: "cp-a", Version: "test", Capabilities: []string{CapabilityBindingFilter}}); err != nil {
		t.Fatal(err)
	}
}

func (f *streamFixture) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), q, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *streamFixture) setRevision(t *testing.T, rev int64) {
	t.Helper()
	f.exec(t, `INSERT INTO gateway_config_revisions (environment_id, revision) VALUES ($1, $2)
		ON CONFLICT (environment_id) DO UPDATE SET revision = EXCLUDED.revision, updated_at = NOW()`, f.env, rev)
}

// open opens a stream of the data plane from addr on instance.
func (f *streamFixture) open(t *testing.T, instance uuid.UUID, addr string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	err := f.streams.Open(context.Background(), f.dp.ID, f.env, Contact{Stream: id.String(), Addr: addr, Version: "1.0"},
		StreamOpen{ID: id, Instance: instance, Capabilities: []string{"consumer-service-binding"}, Form: FormEnforcing})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *streamFixture) report(id uuid.UUID, addr string, withID bool, serving, refused int64) (bool, error) {
	return f.streams.Report(context.Background(), StreamReport{Stream: id, DataPlane: f.dp.ID, Environment: f.env,
		Instance: f.instance, Addr: addr, WithID: withID, Applied: Applied{Serving: serving, Refused: refused}})
}

func (f *streamFixture) view(t *testing.T) *CapabilityView {
	t.Helper()
	v, err := f.streams.Capabilities(context.Background(), f.env)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (f *streamFixture) current(t *testing.T) DataPlane {
	t.Helper()
	list, err := f.dps.List(context.Background(), f.env)
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}
	return list[0]
}

func (f *streamFixture) streamRows(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM data_plane_streams`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestOpeningAStreamMovesTheCurrentPointerAndRecordsItTogether(t *testing.T) {
	f := newStreamFixture(t)
	ctx := context.Background()
	id := f.open(t, f.instance, "10.0.0.5:4431")
	if got := f.current(t); got.LastAddr != "10.0.0.5:4431" {
		t.Fatalf("current record: %+v", got)
	}
	var form, version string
	var caps []string
	var env uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT form, version, capabilities, environment_id FROM data_plane_streams
		WHERE stream_id = $1`, id).Scan(&form, &version, &caps, &env); err != nil {
		t.Fatal(err)
	}
	if form != FormEnforcing || version != "1.0" || !slices.Equal(caps, []string{"consumer-service-binding"}) || env != f.env {
		t.Fatalf("stream row: %s %s %v %s", form, version, caps, env)
	}
	var pointer string
	if err := f.pool.QueryRow(ctx, `SELECT stream_id FROM data_planes WHERE id = $1`, f.dp.ID).Scan(&pointer); err != nil ||
		pointer != id.String() {
		t.Fatalf("pointer %q %v", pointer, err)
	}

	refused := func(env, instance uuid.UUID, want error) {
		t.Helper()
		other := uuid.New()
		err := f.streams.Open(ctx, f.dp.ID, env, Contact{Stream: other.String(), Addr: "10.0.0.9:1"},
			StreamOpen{ID: other, Instance: instance, Form: FormEnforcing})
		if !errors.Is(err, want) {
			t.Fatalf("open: %v, want %v", err, want)
		}
		if err := f.pool.QueryRow(ctx, `SELECT stream_id FROM data_planes WHERE id = $1`, f.dp.ID).Scan(&pointer); err != nil ||
			pointer != id.String() {
			t.Fatalf("a refused open moved the pointer to %q", pointer)
		}
		if f.streamRows(t) != 1 {
			t.Fatal("a refused open left a stream row")
		}
	}
	refused(uuid.New(), f.instance, ErrStreamRefused) // another environment
	stopped := uuid.New()
	f.register(t, stopped)
	if err := f.streams.StopInstance(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	refused(f.env, stopped, ErrInstanceGone)
	refused(f.env, uuid.New(), ErrInstanceGone) // never registered
	expired := uuid.New()
	f.register(t, expired)
	f.exec(t, `UPDATE control_plane_instances SET seen_at = NOW() - interval '91 seconds' WHERE instance_id = $1`, expired)
	refused(f.env, expired, ErrInstanceGone)
	if _, err := f.dps.Revoke(ctx, f.env, "edge-1"); err != nil {
		t.Fatal(err)
	}
	refused(f.env, f.instance, ErrStreamRefused)
}

func TestARevisionIsConfirmedByAReportOnItsOwnStream(t *testing.T) {
	f := newStreamFixture(t)
	ctx := context.Background()
	id := f.open(t, f.instance, "10.0.0.5:4431")
	if v := f.view(t); v.State != StatePending {
		t.Fatalf("opened: %+v", v)
	}
	if err := f.streams.Sent(ctx, id, 5); err != nil {
		t.Fatal(err)
	}
	if v := f.view(t); v.State != StatePending {
		t.Fatalf("sent: %+v", v)
	}
	current, err := f.report(id, "10.0.0.5:4431", true, 5, 0)
	if err != nil || !current {
		t.Fatalf("report: %v %v", current, err)
	}
	v := f.view(t)
	if v.State != StateOK || v.Revision != 5 || len(v.DataPlanes) != 1 || v.DataPlanes[0].Name != "edge-1" {
		t.Fatalf("confirmed: %+v", v)
	}
	if got := f.current(t); got.AppliedRevision == nil || *got.AppliedRevision != 5 {
		t.Fatalf("compatibility record: %+v", got)
	}
	// The next revision: pending until confirmed again.
	f.setRevision(t, 6)
	if v := f.view(t); v.State != StatePending {
		t.Fatalf("revision 6: %+v", v)
	}
}

func TestAReportComingFirstIsNotLostWhenTheSendIsRecordedAfter(t *testing.T) {
	f := newStreamFixture(t)
	ctx := context.Background()
	id := f.open(t, f.instance, "10.0.0.5:4431")
	// Out of order at the registry: the report first.
	if _, err := f.report(id, "10.0.0.5:4431", true, 5, 0); err != nil {
		t.Fatal(err)
	}
	if err := f.streams.Sent(ctx, id, 5); err != nil {
		t.Fatal(err)
	}
	if v := f.view(t); v.State != StateOK {
		t.Fatalf("report then send: %+v", v.DataPlanes)
	}
}

func TestLateReportsNeverMoveAStreamBack(t *testing.T) {
	f := newStreamFixture(t)
	ctx := context.Background()
	id := f.open(t, f.instance, "a:1")
	_ = f.streams.Sent(ctx, id, 6)
	check := func(serving, refused int64, wantApplied, wantRefused int64) {
		t.Helper()
		if _, err := f.report(id, "a:1", true, serving, refused); err != nil {
			t.Fatal(err)
		}
		var applied, ref int64
		if err := f.pool.QueryRow(ctx, `SELECT applied_revision, refused_revision FROM data_plane_streams
			WHERE stream_id = $1`, id).Scan(&applied, &ref); err != nil {
			t.Fatal(err)
		}
		if applied != wantApplied || ref != wantRefused {
			t.Fatalf("after (%d, %d): (%d, %d), want (%d, %d)", serving, refused, applied, ref, wantApplied, wantRefused)
		}
	}
	check(5, 6, 5, 6) // refused 6, serving 5
	check(5, 0, 5, 6) // late: from before the refusal
	check(4, 0, 5, 6) // late
	check(6, 0, 6, 0) // recovered on 6
	check(5, 6, 6, 0) // late again
	check(6, 0, 6, 0) // repeated: idempotent
	f.setRevision(t, 6)
	if v := f.view(t); v.State != StateOK {
		t.Fatalf("recovered: %+v", v.DataPlanes)
	}
}

func TestAReportOfALiveStreamNotCurrentIsKeptApart(t *testing.T) {
	f := newStreamFixture(t)
	ctx := context.Background()
	first := f.open(t, f.instance, "a:1")
	second := f.open(t, f.instance, "b:1") // same certificate, later
	_ = f.streams.Sent(ctx, first, 5)
	_ = f.streams.Sent(ctx, second, 5)
	current, err := f.report(first, "a:1", true, 5, 0)
	if err != nil || current {
		t.Fatalf("the first stream's report: current %v, %v", current, err)
	}
	if got := f.current(t); got.AppliedRevision != nil {
		t.Fatalf("the current record took another stream's report: %+v", got)
	}
	if current, err := f.report(second, "b:1", true, 5, 0); err != nil || !current {
		t.Fatalf("the second stream's report: %v %v", current, err)
	}
	if got := f.current(t); got.AppliedRevision == nil || *got.AppliedRevision != 5 {
		t.Fatalf("current record: %+v", got)
	}
	v := f.view(t)
	if v.State != StateOK || len(v.DataPlanes[0].Streams) != 2 || v.DataPlanes[0].Mixed {
		t.Fatalf("two confirmed streams: %+v", v.DataPlanes)
	}
}

func TestAReportWithoutIDFeedsTheCurrentRecordOnly(t *testing.T) {
	f := newStreamFixture(t)
	ctx := context.Background()
	first := f.open(t, f.instance, "a:1")
	_ = f.streams.Sent(ctx, first, 5)
	if current, err := f.report(first, "a:1", false, 5, 0); err != nil || !current {
		t.Fatalf("no id, current: %v %v", current, err)
	}
	if got := f.current(t); got.AppliedRevision == nil || *got.AppliedRevision != 5 {
		t.Fatalf("compatibility: %+v", got)
	}
	v := f.view(t)
	if v.State != StateUnknown || v.Reasons[ReasonUnconfirmableReport] != 1 {
		t.Fatalf("no id confirms nothing: %+v", v)
	}
	// Not the current stream any more, or another address: nothing written.
	second := f.open(t, f.instance, "b:1")
	for _, c := range []struct {
		id   uuid.UUID
		addr string
	}{{first, "a:1"}, {second, "a:1"}} {
		if current, err := f.report(c.id, c.addr, false, 5, 0); err != nil || current {
			t.Fatalf("no id, %s from %s: %v %v", c.id, c.addr, current, err)
		}
	}
	var reported int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM data_plane_streams WHERE stream_id = $1
		AND reported_at IS NOT NULL`, second).Scan(&reported); err != nil || reported != 0 {
		t.Fatalf("an unmatched report was written: %d %v", reported, err)
	}
	if got := f.current(t); got.AppliedRevision != nil {
		t.Fatalf("an unmatched report reached the current record: %+v", got)
	}
}

func TestReportsOfStreamsGoneOrNotTheCallersAreRefused(t *testing.T) {
	f := newStreamFixture(t)
	ctx := context.Background()
	gone := func(r StreamReport, why string) {
		t.Helper()
		if _, err := f.streams.Report(ctx, r); !errors.Is(err, ErrStreamGone) {
			t.Fatalf("%s: %v", why, err)
		}
	}
	id := f.open(t, f.instance, "a:1")
	base := StreamReport{Stream: id, DataPlane: f.dp.ID, Environment: f.env, Instance: f.instance,
		Addr: "a:1", WithID: true, Applied: Applied{Serving: 5}}
	r := base
	r.Instance = uuid.New()
	gone(r, "another instance")
	r = base
	r.DataPlane = uuid.New()
	gone(r, "another data plane")
	r = base
	r.Environment = uuid.New()
	gone(r, "another environment")
	r = base
	r.Stream = uuid.New()
	gone(r, "unknown stream")
	f.exec(t, `UPDATE data_plane_streams SET seen_at = NOW() - interval '91 seconds' WHERE stream_id = $1`, id)
	gone(base, "expired stream")
	if err := f.streams.Sent(ctx, id, 5); !errors.Is(err, ErrStreamGone) {
		t.Fatalf("sent on an expired stream: %v", err)
	}
	other := f.open(t, f.instance, "b:1")
	if err := f.streams.Close(ctx, other); err != nil {
		t.Fatal(err)
	}
	r = base
	r.Stream = other
	gone(r, "closed stream")
	f.exec(t, `UPDATE control_plane_instances SET seen_at = NOW() - interval '91 seconds'`)
	live := uuid.New()
	f.register(t, live)
	third := f.open(t, live, "c:1")
	f.exec(t, `UPDATE control_plane_instances SET seen_at = NOW() - interval '91 seconds' WHERE instance_id = $1`, live)
	r = base
	r.Stream, r.Instance = third, live
	gone(r, "expired instance")
}

func TestABeatRenewsOpenLiveStreamsOnly(t *testing.T) {
	f := newStreamFixture(t)
	ctx := context.Background()
	live, closed, expired := f.open(t, f.instance, "a:1"), f.open(t, f.instance, "b:1"), f.open(t, f.instance, "c:1")
	_ = f.streams.Close(ctx, closed)
	f.exec(t, `UPDATE data_plane_streams SET seen_at = NOW() - interval '91 seconds' WHERE stream_id IN ($1, $2)`, expired, live)
	f.exec(t, `UPDATE data_plane_streams SET seen_at = NOW() - interval '30 seconds' WHERE stream_id = $1`, live)
	alive, lost, err := f.streams.Beat(ctx, f.instance, []uuid.UUID{live, closed, expired})
	if err != nil || !alive {
		t.Fatalf("beat: %v %v", alive, err)
	}
	slices.SortFunc(lost, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	want := []uuid.UUID{closed, expired}
	slices.SortFunc(want, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	if !slices.Equal(lost, want) {
		t.Fatalf("lost %v, want %v", lost, want)
	}
	var fresh, reopened, revived int
	_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM data_plane_streams WHERE stream_id = $1
		AND seen_at > NOW() - interval '5 seconds'`, live).Scan(&fresh)
	_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM data_plane_streams WHERE stream_id = $1 AND closed_at IS NULL`, closed).Scan(&reopened)
	_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM data_plane_streams WHERE stream_id = $1
		AND seen_at > NOW() - interval '90 seconds'`, expired).Scan(&revived)
	if fresh != 1 || reopened != 0 || revived != 0 {
		t.Fatalf("fresh %d, reopened %d, revived %d", fresh, reopened, revived)
	}
	// An instance past its TTL is not renewed, nor are its streams.
	f.exec(t, `UPDATE control_plane_instances SET seen_at = NOW() - interval '91 seconds' WHERE instance_id = $1`, f.instance)
	f.exec(t, `UPDATE data_plane_streams SET seen_at = NOW() - interval '30 seconds' WHERE stream_id = $1`, live)
	alive, _, err = f.streams.Beat(ctx, f.instance, []uuid.UUID{live})
	if err != nil || alive {
		t.Fatalf("an expired instance beat: %v %v", alive, err)
	}
	_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM data_plane_streams WHERE stream_id = $1
		AND seen_at > NOW() - interval '5 seconds'`, live).Scan(&fresh)
	if fresh != 0 {
		t.Fatal("an expired instance renewed a stream")
	}
}

func TestStoppingAnInstanceClosesItsStreams(t *testing.T) {
	f := newStreamFixture(t)
	ctx := context.Background()
	other := uuid.New()
	f.register(t, other)
	mine, theirs := f.open(t, f.instance, "a:1"), f.open(t, other, "b:1")
	if err := f.streams.StopInstance(ctx, f.instance); err != nil {
		t.Fatal(err)
	}
	var open []uuid.UUID
	rows, _ := f.pool.Query(ctx, `SELECT stream_id FROM data_plane_streams WHERE closed_at IS NULL`)
	for rows.Next() {
		var id uuid.UUID
		_ = rows.Scan(&id)
		open = append(open, id)
	}
	if !slices.Equal(open, []uuid.UUID{theirs}) {
		t.Fatalf("open after the stop: %v (mine %s)", open, mine)
	}
	if alive, _, _ := f.streams.Beat(ctx, f.instance, nil); alive {
		t.Fatal("a stopped instance beat")
	}
}

func TestTheSweepRemovesOldHistoryInBatches(t *testing.T) {
	f := newStreamFixture(t)
	ctx := context.Background()
	f.streams.Batch = 2
	old := uuid.New()
	f.register(t, old)
	var closed []uuid.UUID
	for i := 0; i < 3; i++ {
		id := f.open(t, old, "a:1")
		_ = f.streams.Close(ctx, id)
		closed = append(closed, id)
	}
	recent := f.open(t, f.instance, "b:1")
	_ = f.streams.Close(ctx, recent)
	expiredOpen := f.open(t, f.instance, "c:1")
	live := f.open(t, f.instance, "d:1")
	f.exec(t, `UPDATE data_plane_streams SET closed_at = NOW() - interval '25 hours' WHERE stream_id = ANY($1)`, closed)
	f.exec(t, `UPDATE data_plane_streams SET seen_at = NOW() - interval '91 seconds' WHERE stream_id = $1`, expiredOpen)
	f.exec(t, `UPDATE control_plane_instances SET stopped_at = NOW() - interval '25 hours' WHERE instance_id = $1`, old)

	n, err := f.streams.Sweep(ctx)
	if err != nil || n != 2 {
		t.Fatalf("first sweep: %d %v", n, err)
	}
	var instances int
	_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM control_plane_instances WHERE instance_id = $1`, old).Scan(&instances)
	if instances != 1 {
		t.Fatal("an instance still referenced was removed")
	}
	for n > 0 {
		if n, err = f.streams.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var left []uuid.UUID
	rows, _ := f.pool.Query(ctx, `SELECT stream_id FROM data_plane_streams ORDER BY opened_at`)
	for rows.Next() {
		var id uuid.UUID
		_ = rows.Scan(&id)
		left = append(left, id)
	}
	if !slices.Equal(left, []uuid.UUID{recent, expiredOpen, live}) {
		t.Fatalf("left %v", left)
	}
	var expiredClosed, liveOpen int
	_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM data_plane_streams WHERE stream_id = $1 AND closed_at IS NOT NULL`, expiredOpen).Scan(&expiredClosed)
	_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM data_plane_streams WHERE stream_id = $1 AND closed_at IS NULL`, live).Scan(&liveOpen)
	if expiredClosed != 1 || liveOpen != 1 {
		t.Fatalf("expired closed %d, live open %d", expiredClosed, liveOpen)
	}
	_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM control_plane_instances WHERE instance_id = $1`, old).Scan(&instances)
	if instances != 0 {
		t.Fatal("an old instance without streams was kept")
	}
}

func TestTheViewSeesControlPlanesThatRecordNoStream(t *testing.T) {
	f := newStreamFixture(t)
	ctx := context.Background()
	// A later stream from a control plane that records none: the pointer
	// names a stream the registry does not know.
	id := f.open(t, f.instance, "a:1")
	_ = f.streams.Sent(ctx, id, 5)
	_, _ = f.report(id, "a:1", true, 5, 0)
	if err := f.dps.Opened(ctx, f.dp.ID, Contact{Stream: "legacy-stream", Addr: "x:1"}); err != nil {
		t.Fatal(err)
	}
	v := f.view(t)
	if v.State != StateUnknown || v.Reasons[ReasonUndeclaredControlPlane] != 1 || v.Scope != ScopeObservedStreams {
		t.Fatalf("undeclared after: %+v", v)
	}
	// The other order: the earlier control plane first. Its stream is out
	// of sight, ok speaks of the streams observed only.
	g := newStreamFixture(t)
	if err := g.dps.Opened(ctx, g.dp.ID, Contact{Stream: "legacy-stream", Addr: "x:1"}); err != nil {
		t.Fatal(err)
	}
	id = g.open(t, g.instance, "a:1")
	_ = g.streams.Sent(ctx, id, 5)
	_, _ = g.report(id, "a:1", true, 5, 0)
	if v := g.view(t); v.State != StateOK || v.Scope != ScopeObservedStreams {
		t.Fatalf("undeclared before: %+v", v)
	}
}

func TestTheViewCountsLiveEvidenceOnly(t *testing.T) {
	f := newStreamFixture(t)
	ctx := context.Background()
	id := f.open(t, f.instance, "a:1")
	_ = f.streams.Sent(ctx, id, 5)
	_, _ = f.report(id, "a:1", true, 5, 0)
	other := f.open(t, f.instance, "b:1") // same certificate
	_ = f.streams.Sent(ctx, other, 5)
	_, _ = f.report(other, "b:1", true, 5, 0)
	// One connection expires, the other still holds.
	f.exec(t, `UPDATE data_plane_streams SET seen_at = NOW() - interval '91 seconds' WHERE stream_id = $1`, id)
	if v := f.view(t); v.State != StateOK || len(v.DataPlanes[0].Streams) != 1 {
		t.Fatalf("one stream left: %+v", v.DataPlanes)
	}
	// The instance expires: none left, whatever the streams' own beats.
	f.exec(t, `UPDATE data_plane_streams SET seen_at = NOW()`)
	f.exec(t, `UPDATE control_plane_instances SET seen_at = NOW() - interval '91 seconds'`)
	if v := f.view(t); v.State != StateUnknown || v.Reasons[ReasonNoLiveStream] != 1 {
		t.Fatalf("instance gone: %+v", v)
	}
	// Revoked data planes leave the view; none left is none.
	if _, err := f.dps.Revoke(ctx, f.env, "edge-1"); err != nil {
		t.Fatal(err)
	}
	if v := f.view(t); v.State != StateNone || len(v.DataPlanes) != 0 {
		t.Fatalf("revoked: %+v", v)
	}
}

func TestAnExpiredCertificateIsNotConfirmed(t *testing.T) {
	f := newStreamFixture(t)
	ctx := context.Background()
	id := f.open(t, f.instance, "a:1")
	_ = f.streams.Sent(ctx, id, 5)
	_, _ = f.report(id, "a:1", true, 5, 0)
	f.exec(t, `UPDATE data_planes SET cert_expires_at = NOW() - interval '1 minute'`)
	if v := f.view(t); v.State != StateUnknown || v.Reasons[ReasonCertificateExpired] != 1 {
		t.Fatalf("expired certificate: %+v", v)
	}
}

// The heartbeat rewrites seen_at on every stream every 30 s: no index may
// cover it, or no update is HOT.
func TestTheHeartbeatColumnIsNotIndexed(t *testing.T) {
	pool, _ := testPool(t)
	ctx := context.Background()
	for _, table := range []string{"data_plane_streams", "control_plane_instances"} {
		rows, err := pool.Query(ctx, `SELECT indexdef FROM pg_indexes WHERE tablename = $1`, table)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for rows.Next() {
			var def string
			_ = rows.Scan(&def)
			n++
			if strings.Contains(def, "seen_at") {
				t.Errorf("%s: %s", table, def)
			}
		}
		if n == 0 {
			t.Errorf("%s: no index at all", table)
		}
		var options []string
		if err := pool.QueryRow(ctx, `SELECT coalesce(reloptions, '{}') FROM pg_class WHERE relname = $1`, table).
			Scan(&options); err != nil || !slices.Contains(options, "fillfactor=70") {
			t.Errorf("%s options %v %v", table, options, err)
		}
	}
}
