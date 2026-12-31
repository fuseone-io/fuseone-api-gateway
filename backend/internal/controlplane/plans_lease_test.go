// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

// Streams that enforce plans (capability api-plans): the configuration
// with the derived plan kinds, its access generation, the first lease with
// it, renewals only after this stream confirmed what it serves (P1b-2).

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/repository"
)

var leaseNow = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

// fakePlans is the plan source: the variant it hands, and the lease state
// read again before sending and renewing (the variant's own unless set).
type fakePlans struct {
	mu       sync.Mutex
	variant  repository.PlanVariant
	state    *repository.LeaseState
	variants int
}

func (f *fakePlans) PlanVariant(_ context.Context, _ uuid.UUID) (repository.PlanVariant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.variants++
	return f.variant, nil
}

func (f *fakePlans) LeaseState(_ context.Context, _ uuid.UUID) (repository.LeaseState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state != nil {
		return *f.state, nil
	}
	return f.variant.State, nil
}

func (f *fakePlans) set(v repository.PlanVariant) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.variant, f.state = v, nil
}

func (f *fakePlans) setState(s repository.LeaseState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = &s
}

func (f *fakePlans) reads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.variants
}

var incarnation = uuid.MustParse("6f1c2c51-1d0f-4f0e-9d0e-6a3f0b9f1a01")

func grantable(rev, gen int64) repository.LeaseState {
	return repository.LeaseState{HasRevision: true, ConfigRevision: rev, HasGeneration: true,
		Desired: gen, Materialized: gen, Incarnation: incarnation, WindowSeconds: 300, WindowAccepted: true, Now: leaseNow}
}

func variantAt(rev, gen int64) repository.PlanVariant {
	return repository.PlanVariant{Revision: rev, State: grantable(rev, gen), Complete: true,
		JSON: []byte(fmt.Sprintf(`{"routes":[],"consumers":[],"plan_manifests":[{"id":"a","g":%d}],"plans":[],"plan_access":[]}`, gen))}
}

func startPlans(t *testing.T, tune func(*Server)) (*env, *fakePlans) {
	t.Helper()
	fp := &fakePlans{}
	e := startTuned(t, func(s *Server) {
		s.Plans = fp
		s.RenewEvery = 50 * time.Millisecond
		if tune != nil {
			tune(s)
		}
	})
	return e, fp
}

// messages reads stream in the background, one channel per stream.
func messages(t *testing.T, stream pb.ConfigDiscovery_WatchClient) <-chan *pb.ConfigSnapshot {
	t.Helper()
	out := make(chan *pb.ConfigSnapshot, 16)
	go func() {
		defer close(out)
		for {
			m, err := stream.Recv()
			if err != nil {
				return
			}
			out <- m
		}
	}()
	return out
}

func nextMsg(t *testing.T, msgs <-chan *pb.ConfigSnapshot, what string) *pb.ConfigSnapshot {
	t.Helper()
	select {
	case m, ok := <-msgs:
		if !ok {
			t.Fatalf("%s: stream ended", what)
		}
		return m
	case <-time.After(3 * time.Second):
		t.Fatalf("%s: nothing came", what)
	}
	return nil
}

func noMsg(t *testing.T, msgs <-chan *pb.ConfigSnapshot, d time.Duration, what string) {
	t.Helper()
	select {
	case m, ok := <-msgs:
		if ok {
			t.Fatalf("%s: got %v", what, m)
		}
	case <-time.After(d):
	}
}

func watchPlans(t *testing.T, c pb.ConfigDiscoveryClient) (pb.ConfigDiscovery_WatchClient, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	stream, err := c.Watch(ctx, &pb.WatchRequest{Version: "test", Hostname: "h",
		Capabilities: []string{CapabilityAPIPlans, CapabilityServiceBinding}})
	if err != nil {
		t.Fatal(err)
	}
	return stream, cancel
}

func confirm(t *testing.T, c pb.ConfigDiscoveryClient, r *pb.ApplyReport) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := c.Report(ctx, r)
	return err
}

func wantLease(t *testing.T, l *pb.AccessLease, env uuid.UUID, rev, gen uint64, now time.Time) {
	t.Helper()
	if l == nil {
		t.Fatal("no lease")
	}
	if l.EnvironmentId != env.String() || l.ConfigRevision != rev || l.AccessGeneration != gen ||
		l.IssuedAtUnixMs != now.UnixMilli() || l.NotAfterUnixMs != now.Add(300*time.Second).UnixMilli() {
		t.Fatalf("lease %v, want env %s rev %d gen %d from %v", l, env, rev, gen, now)
	}
}

// A stream that does not announce api-plans is served as before: the
// generic configuration, no generation, no lease, no plan read.
func TestAStreamWithoutPlansGetsNoPlanResources(t *testing.T) {
	e, fp := startPlans(t, nil)
	fp.set(variantAt(7, 3))
	e.src.set(e.envID, 4)
	c, _ := e.dataPlane(t, "edge-1", true)
	first := nextMsg(t, messages(t, watch(t, c)), "first")
	if string(first.Config) != `{"rev":4}` || first.AccessGeneration != 0 || first.Lease != nil || first.LeaseRenewal != nil {
		t.Fatalf("plain stream got %v", first)
	}
	if fp.reads() != 0 {
		t.Fatal("the plan variant was read for a plain stream")
	}
}

// The first snapshot of a plans stream is the variant, with its access
// generation and a first lease from the authoritative read: no earlier
// confirmation is needed.
func TestAPlansStreamGetsTheVariantAndAFirstLease(t *testing.T) {
	e, fp := startPlans(t, nil)
	fp.set(variantAt(7, 3))
	c, _ := e.dataPlane(t, "edge-1", true)
	stream, _ := watchPlans(t, c)
	first := nextMsg(t, messages(t, stream), "first")
	if first.Revision != 7 || first.AccessGeneration != 3 || !strings.Contains(string(first.Config), `"plan_manifests"`) ||
		first.LeaseRenewal != nil || first.Stream == "" {
		t.Fatalf("first %v", first)
	}
	wantLease(t, first.Lease, e.envID, 7, 3, leaseNow)
}

// No first lease unless the read grants one and the variant is whole; the
// configuration still goes, without it.
func TestNoFirstLeaseUnlessGrantable(t *testing.T) {
	for name, change := range map[string]func(v *repository.PlanVariant) *repository.LeaseState{
		"not converged": func(v *repository.PlanVariant) *repository.LeaseState { v.State.Desired++; return nil },
		"no window":     func(v *repository.PlanVariant) *repository.LeaseState { v.State.WindowAccepted = false; return nil },
		"no generation": func(v *repository.PlanVariant) *repository.LeaseState { v.State.HasGeneration = false; return nil },
		"incomplete":    func(v *repository.PlanVariant) *repository.LeaseState { v.Complete = false; return nil },
		// Between the read and the send, the state moved on.
		"moved before sending": func(v *repository.PlanVariant) *repository.LeaseState {
			s := grantable(7, 4)
			return &s
		},
		"another generation row": func(v *repository.PlanVariant) *repository.LeaseState {
			s := v.State
			s.Incarnation = uuid.New()
			return &s
		},
		"another revision": func(v *repository.PlanVariant) *repository.LeaseState {
			s := grantable(8, 3)
			return &s
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, fp := startPlans(t, nil)
			v := variantAt(7, 3)
			later := change(&v)
			fp.set(v)
			if later != nil {
				fp.setState(*later)
			}
			c, _ := e.dataPlane(t, "edge-1", true)
			stream, _ := watchPlans(t, c)
			first := nextMsg(t, messages(t, stream), "first")
			if first.Revision != 7 || len(first.Config) == 0 || first.Lease != nil {
				t.Fatalf("first %v", first)
			}
		})
	}
}

// A renewal goes only after this stream confirmed the revision and
// generation it was sent, and comes from a new authoritative read: alone,
// with no configuration and no revision.
func TestARenewalNeedsThisStreamsConfirmation(t *testing.T) {
	e, fp := startPlans(t, nil)
	fp.set(variantAt(7, 3))
	c, _ := e.dataPlane(t, "edge-1", true)
	stream, _ := watchPlans(t, c)
	msgs := messages(t, stream)
	first := nextMsg(t, msgs, "first")
	noMsg(t, msgs, 300*time.Millisecond, "a renewal before any confirmation")

	later := grantable(7, 3)
	later.Now = leaseNow.Add(time.Minute)
	fp.setState(later)
	if err := confirm(t, c, &pb.ApplyReport{Serving: 7, ConfirmedAccessGeneration: 3, Stream: first.Stream}); err != nil {
		t.Fatal(err)
	}
	r := nextMsg(t, msgs, "renewal")
	if r.LeaseRenewal == nil || r.Lease != nil || len(r.Config) != 0 || r.Revision != 0 || r.Stream != first.Stream {
		t.Fatalf("renewal %v", r)
	}
	wantLease(t, r.LeaseRenewal, e.envID, 7, 3, later.Now)
}

// What confirms nothing: another generation or revision, a refusal, an
// error in plan protection, a report that names no stream. An error
// elsewhere does not hold the renewal back.
func TestReportsThatConfirmNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		report func(stream string) *pb.ApplyReport
		renews bool
	}{
		"other generation": {func(s string) *pb.ApplyReport {
			return &pb.ApplyReport{Serving: 7, ConfirmedAccessGeneration: 2, Stream: s}
		}, false},
		"no generation": {func(s string) *pb.ApplyReport { return &pb.ApplyReport{Serving: 7, Stream: s} }, false},
		"other revision": {func(s string) *pb.ApplyReport {
			return &pb.ApplyReport{Serving: 6, ConfirmedAccessGeneration: 3, Stream: s}
		}, false},
		"refused": {func(s string) *pb.ApplyReport {
			return &pb.ApplyReport{Serving: 7, ConfirmedAccessGeneration: 3, Refused: 7, Error: "bad", Stream: s}
		}, false},
		"plan error": {func(s string) *pb.ApplyReport {
			return &pb.ApplyReport{Serving: 7, ConfirmedAccessGeneration: 3, Errors: []string{"plan_access s1: bad key"}, Stream: s}
		}, false},
		"no stream named": {func(string) *pb.ApplyReport {
			return &pb.ApplyReport{Serving: 7, ConfirmedAccessGeneration: 3}
		}, false},
		"route error": {func(s string) *pb.ApplyReport {
			return &pb.ApplyReport{Serving: 7, ConfirmedAccessGeneration: 3, Errors: []string{"route r9: script: x"}, Stream: s}
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			e, fp := startPlans(t, nil)
			fp.set(variantAt(7, 3))
			c, _ := e.dataPlane(t, "edge-1", true)
			stream, _ := watchPlans(t, c)
			msgs := messages(t, stream)
			first := nextMsg(t, msgs, "first")
			_ = confirm(t, c, tc.report(first.Stream))
			if tc.renews {
				if r := nextMsg(t, msgs, "renewal"); r.LeaseRenewal == nil {
					t.Fatalf("got %v", r)
				}
				return
			}
			noMsg(t, msgs, 300*time.Millisecond, "a renewal")
		})
	}
}

// A new access generation at the same revision reaches the plans stream
// as a whole snapshot with a first lease, and needs a confirmation again;
// a plain stream gets nothing.
func TestANewGenerationAtTheSameRevisionIsSent(t *testing.T) {
	e, fp := startPlans(t, nil)
	fp.set(variantAt(7, 3))
	e.src.set(e.envID, 7)
	c, _ := e.dataPlane(t, "edge-1", true)
	stream, _ := watchPlans(t, c)
	msgs := messages(t, stream)
	first := nextMsg(t, msgs, "first")
	plain, _ := e.dataPlane(t, "edge-2", true)
	plainMsgs := messages(t, watch(t, plain))
	nextMsg(t, plainMsgs, "plain first")
	if err := confirm(t, c, &pb.ApplyReport{Serving: 7, ConfirmedAccessGeneration: 3, Stream: first.Stream}); err != nil {
		t.Fatal(err)
	}
	if r := nextMsg(t, msgs, "renewal"); r.LeaseRenewal == nil {
		t.Fatalf("got %v", r)
	}

	fp.set(variantAt(7, 4))
	_ = e.hub.Changed(context.Background(), e.envID)
	var m *pb.ConfigSnapshot
	for m = nextMsg(t, msgs, "new generation"); m.LeaseRenewal != nil; m = nextMsg(t, msgs, "new generation") {
	}
	if m.Revision != 7 || m.AccessGeneration != 4 || !strings.Contains(string(m.Config), `"g":4`) {
		t.Fatalf("new generation %v", m)
	}
	wantLease(t, m.Lease, e.envID, 7, 4, leaseNow)
	noMsg(t, msgs, 300*time.Millisecond, "a renewal of the new generation before its confirmation")
	noMsg(t, plainMsgs, 100*time.Millisecond, "the plain stream")
}

// Once the state moves past what was confirmed, renewals stop; the newer
// variant, once converged, goes whole even without a notification.
func TestRenewalsStopWhenTheStateMoves(t *testing.T) {
	e, fp := startPlans(t, nil)
	fp.set(variantAt(7, 3))
	c, _ := e.dataPlane(t, "edge-1", true)
	stream, _ := watchPlans(t, c)
	msgs := messages(t, stream)
	first := nextMsg(t, msgs, "first")
	if err := confirm(t, c, &pb.ApplyReport{Serving: 7, ConfirmedAccessGeneration: 3, Stream: first.Stream}); err != nil {
		t.Fatal(err)
	}
	nextMsg(t, msgs, "renewal")
	moving := grantable(7, 3)
	moving.Desired = 4
	fp.setState(moving)
	// Drain a renewal already on its way.
	select {
	case <-msgs:
	case <-time.After(100 * time.Millisecond):
	}
	noMsg(t, msgs, 300*time.Millisecond, "a renewal of a moving state")

	fp.set(variantAt(7, 4))
	m := nextMsg(t, msgs, "the converged variant")
	if m.AccessGeneration != 4 || m.Lease == nil || len(m.Config) == 0 {
		t.Fatalf("got %v", m)
	}
}

// A new stream starts unconfirmed, whatever the previous one confirmed,
// and the previous stream's id confirms nothing on it.
func TestReconnectingNeedsANewConfirmation(t *testing.T) {
	e, fp := startPlans(t, nil)
	fp.set(variantAt(7, 3))
	c, _ := e.dataPlane(t, "edge-1", true)
	s1, cancel1 := watchPlans(t, c)
	m1 := messages(t, s1)
	first := nextMsg(t, m1, "first")
	if err := confirm(t, c, &pb.ApplyReport{Serving: 7, ConfirmedAccessGeneration: 3, Stream: first.Stream}); err != nil {
		t.Fatal(err)
	}
	nextMsg(t, m1, "renewal")
	cancel1()

	s2, _ := watchPlans(t, c)
	m2 := messages(t, s2)
	again := nextMsg(t, m2, "first again")
	if again.Lease == nil || again.Stream == first.Stream {
		t.Fatalf("first again %v", again)
	}
	noMsg(t, m2, 300*time.Millisecond, "a renewal carried over")
	err := confirm(t, c, &pb.ApplyReport{Serving: 7, ConfirmedAccessGeneration: 3, Stream: first.Stream})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("the old stream's report: %v", err)
	}
	noMsg(t, m2, 300*time.Millisecond, "a renewal from the old stream's report")
	if err := confirm(t, c, &pb.ApplyReport{Serving: 7, ConfirmedAccessGeneration: 3, Stream: again.Stream}); err != nil {
		t.Fatal(err)
	}
	if r := nextMsg(t, m2, "renewal"); r.LeaseRenewal == nil {
		t.Fatalf("got %v", r)
	}
}

// A variant over the budget, as the message would be sent, is not sent.
func TestAVariantOverBudgetIsNotSent(t *testing.T) {
	e, fp := startPlans(t, func(s *Server) { s.MaxVariantBytes = 64 })
	fp.set(variantAt(7, 3))
	c, _ := e.dataPlane(t, "edge-1", true)
	stream, _ := watchPlans(t, c)
	_, err := stream.Recv()
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("over budget: %v", err)
	}
}

// Without a plan source the capability changes nothing.
func TestNoPlanSourceServesPlainly(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	c, _ := e.dataPlane(t, "edge-1", true)
	stream, _ := watchPlans(t, c)
	first := nextMsg(t, messages(t, stream), "first")
	if string(first.Config) != `{"rev":4}` || first.Lease != nil || first.AccessGeneration != 0 {
		t.Fatalf("first %v", first)
	}
}

type fakeProjections struct {
	mu        sync.Mutex
	pending   []uuid.UUID
	projected []uuid.UUID
	fail      uuid.UUID
}

func (f *fakeProjections) PendingProjections(context.Context) ([]uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.pending), nil
}

func (f *fakeProjections) Project(_ context.Context, env uuid.UUID) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.projected = append(f.projected, env)
	if env == f.fail {
		return 0, errors.New("projection failed")
	}
	f.pending = slices.DeleteFunc(f.pending, func(e uuid.UUID) bool { return e == env })
	return 1, nil
}

// The projector projects every environment ahead of its projection, each
// apart: one failing holds back no other.
func TestTheProjectorProjectsEachPendingEnvironment(t *testing.T) {
	a, b, bad := uuid.New(), uuid.New(), uuid.New()
	store := &fakeProjections{pending: []uuid.UUID{bad, a, b}, fail: bad}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := NewPlanProjector(store, 10*time.Millisecond, zap.NewNop())
	go p.Run(ctx)
	within(t, 3*time.Second, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return slices.Contains(store.projected, a) && slices.Contains(store.projected, b) &&
			slices.Equal(store.pending, []uuid.UUID{bad})
	}, "both projected")
}
