// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"crypto/tls"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/repository"
)

// sameCert returns n clients, each on its own connection, of one data
// plane certificate.
func (e *env) sameCert(t *testing.T, name string, n int) ([]pb.ConfigDiscoveryClient, uuid.UUID) {
	t.Helper()
	certPEM, keyPEM, serial, err := e.ca.IssueDataPlane(name, "production", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	e.dps.mu.Lock()
	e.dps.dps[serial] = &repository.DataPlane{ID: id, EnvironmentID: e.envID,
		EnvironmentSlug: "production", Name: name, CertSerial: serial}
	e.dps.mu.Unlock()
	pair, _ := tls.X509KeyPair(certPEM, keyPEM)
	var out []pb.ConfigDiscoveryClient
	for range n {
		out = append(out, e.client(t, &tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: e.caPool,
			ServerName: "127.0.0.1"}))
	}
	return out, id
}

func within(t *testing.T, d time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (e *env) locked(f func(d *fakeDataPlanes)) {
	e.dps.mu.Lock()
	defer e.dps.mu.Unlock()
	f(e.dps)
}

func TestEachWatchCallCarriesAStreamOfItsOwn(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	c, _ := e.dataPlane(t, "edge-1", true)
	one, two := watch(t, c), watch(t, c)
	a, err := one.Recv()
	if err != nil {
		t.Fatal(err)
	}
	b, err := two.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if a.Stream == "" || b.Stream == "" || a.Stream == b.Stream {
		t.Fatalf("streams %q and %q", a.Stream, b.Stream)
	}
	e.src.set(e.envID, 5)
	_ = e.hub.Changed(context.Background(), e.envID)
	next, err := one.Recv()
	if err != nil || next.Revision != 5 || next.Stream != a.Stream {
		t.Fatalf("next on the same call: %v %v", next, err)
	}
	e.locked(func(d *fakeDataPlanes) {
		for i, o := range d.opens {
			if o.Instance != e.presence.Instance() || d.opened[i].Stream != o.ID.String() {
				t.Fatalf("open %d: %+v %+v", i, o, d.opened[i])
			}
		}
		if len(d.opens) != 2 || (d.opens[0].ID.String() != a.Stream && d.opens[1].ID.String() != a.Stream) {
			t.Fatalf("opens %+v", d.opens)
		}
	})
}

func TestAReportWaitsUntilItsSendIsRecorded(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	release := make(chan struct{})
	e.locked(func(d *fakeDataPlanes) { d.sentHook = func(uuid.UUID, int64) { <-release } })
	c, _ := e.dataPlane(t, "edge-1", true)
	snap, err := watch(t, c).Recv()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := c.Report(ctx, &pb.ApplyReport{Serving: 4, Stream: snap.Stream})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the report did not wait for its send to be recorded: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	e.locked(func(d *fakeDataPlanes) {
		want := []string{"sent " + snap.Stream + " 4", "report " + snap.Stream}
		if !slices.Equal(d.events, want) {
			t.Fatalf("events %v, want %v", d.events, want)
		}
	})
}

func TestAReportThatCannotWaitIsRetriedNotLost(t *testing.T) {
	e := startTuned(t, func(s *Server) { s.ReportWait = 100 * time.Millisecond })
	e.src.set(e.envID, 4)
	release := make(chan struct{})
	e.locked(func(d *fakeDataPlanes) { d.sentHook = func(uuid.UUID, int64) { <-release } })
	c, _ := e.dataPlane(t, "edge-1", true)
	snap, err := watch(t, c).Recv()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Report(ctx, &pb.ApplyReport{Serving: 4, Stream: snap.Stream}); status.Code(err) != codes.Unavailable {
		t.Fatalf("want Unavailable while the send is being recorded, got %v", err)
	}
	close(release)
	within(t, 2*time.Second, func() bool {
		_, err := c.Report(ctx, &pb.ApplyReport{Serving: 4, Stream: snap.Stream})
		return err == nil
	}, "the report is never taken")
	e.locked(func(d *fakeDataPlanes) {
		if len(d.events) != 2 || !strings.HasPrefix(d.events[0], "sent ") {
			t.Fatalf("events %v", d.events)
		}
	})
}

func TestASendNotRecordedEndsTheStream(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	e.locked(func(d *fakeDataPlanes) { d.failSent = true })
	c, _ := e.dataPlane(t, "edge-1", true)
	stream := watch(t, c)
	snap, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); status.Code(err) != codes.Unavailable {
		t.Fatalf("want the stream ended Unavailable, got %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	within(t, 2*time.Second, func() bool {
		_, err := c.Report(ctx, &pb.ApplyReport{Serving: 4, Stream: snap.Stream})
		return status.Code(err) == codes.FailedPrecondition
	}, "a report of the ended stream is still taken")
	e.locked(func(d *fakeDataPlanes) {
		if !slices.Contains(d.events, "close "+snap.Stream) || len(d.applied) != 0 {
			t.Fatalf("events %v, applied %v", d.events, d.applied)
		}
	})
}

func TestAReportNamesALiveStreamOfItsCaller(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	c, _ := e.dataPlane(t, "edge-1", true)
	other, _ := e.dataPlane(t, "edge-2", true)
	mine, err := watch(t, c).Recv()
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := watch(t, other).Recv()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, id := range []string{"not-a-uuid", uuid.NewString(), theirs.Stream} {
		if _, err := c.Report(ctx, &pb.ApplyReport{Serving: 4, Stream: id}); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("stream %q: want FailedPrecondition, got %v", id, err)
		}
	}
	e.locked(func(d *fakeDataPlanes) {
		if len(d.applied) != 0 || slices.ContainsFunc(d.events, func(s string) bool { return strings.HasPrefix(s, "report") }) {
			t.Fatalf("a foreign stream id was taken, or the address used instead: %v %v", d.applied, d.events)
		}
	})
	if _, err := c.Report(ctx, &pb.ApplyReport{Serving: 4, Stream: mine.Stream}); err != nil {
		t.Fatal(err)
	}
}

func TestAReportOfALiveStreamNotCurrentIsAcknowledged(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	clients, id := e.sameCert(t, "edge-1", 2)
	first, err := watch(t, clients[0]).Recv()
	if err != nil {
		t.Fatal(err)
	}
	second, err := watch(t, clients[1]).Recv() // the current one from now on
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := clients[0].Report(ctx, &pb.ApplyReport{Serving: 4, Stream: first.Stream}); err != nil {
		t.Fatalf("the earlier stream's report: %v", err)
	}
	e.locked(func(d *fakeDataPlanes) {
		if len(d.applied) != 0 {
			t.Fatalf("the current record took the earlier stream's report: %v", d.applied)
		}
	})
	if _, err := clients[1].Report(ctx, &pb.ApplyReport{Serving: 4, Stream: second.Stream}); err != nil {
		t.Fatal(err)
	}
	e.locked(func(d *fakeDataPlanes) {
		if len(d.applied) != 1 || d.applied[0].id != id {
			t.Fatalf("applied %v", d.applied)
		}
	})
}

func TestAReportWithoutIDNeedsOneLocalStreamFromItsAddress(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	c, _ := e.dataPlane(t, "edge-1", true)
	// Two Watch calls on one connection: one address, two streams.
	for _, s := range []pb.ConfigDiscovery_WatchClient{watch(t, c), watch(t, c)} {
		if _, err := s.Recv(); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Report(ctx, &pb.ApplyReport{Serving: 4}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("ambiguous: want FailedPrecondition, got %v", err)
	}
	e.locked(func(d *fakeDataPlanes) {
		if slices.ContainsFunc(d.events, func(s string) bool { return strings.HasPrefix(s, "report") }) {
			t.Fatalf("an ambiguous report was written: %v", d.events)
		}
	})
}

func TestReportNumbersBeyondTheRegistryAreRefused(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	c, _ := e.dataPlane(t, "edge-1", true)
	snap, err := watch(t, c).Recv()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, r := range []*pb.ApplyReport{{Serving: math.MaxInt64 + 1, Stream: snap.Stream},
		{Serving: 4, Refused: math.MaxUint64, Stream: snap.Stream}, {Serving: math.MaxUint64}} {
		if _, err := c.Report(ctx, r); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%v: want InvalidArgument, got %v", r, err)
		}
	}
	e.locked(func(d *fakeDataPlanes) {
		if len(d.applied) != 0 {
			t.Fatalf("recorded %v", d.applied)
		}
	})
}

var token = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

func TestCapabilitiesAreCleanedButTheFormFollowsTheRequest(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	c, _ := e.dataPlane(t, "edge-1", true)
	caps := []string{"Bad Token", strings.Repeat("a", 100), "dup", "dup", "\x00ctl"}
	for i := range 33 {
		caps = append(caps, fmt.Sprintf("c-%02d", i))
	}
	caps = append(caps, CapabilityServiceBinding)
	for _, req := range []*pb.WatchRequest{{Capabilities: caps},
		{Capabilities: []string{" " + CapabilityServiceBinding}}} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s, err := c.Watch(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Recv(); err != nil {
			t.Fatal(err)
		}
	}
	e.locked(func(d *fakeDataPlanes) {
		got := d.opens[0]
		if len(got.Capabilities) > 32 || !slices.IsSorted(got.Capabilities) ||
			len(slices.Compact(slices.Clone(got.Capabilities))) != len(got.Capabilities) {
			t.Fatalf("kept %v", got.Capabilities)
		}
		for _, c := range got.Capabilities {
			if !token.MatchString(c) {
				t.Fatalf("kept %q", c)
			}
		}
		if got.Form != repository.FormEnforcing || slices.Contains(got.Capabilities, CapabilityServiceBinding) {
			t.Fatalf("the form follows the request, not the list kept: %+v", got)
		}
		if d.opens[1].Form != repository.FormLegacy {
			t.Fatalf("an inexact name enforces nothing: %+v", d.opens[1])
		}
	})
}

func TestWhatADataPlaneTellsOfItselfIsBounded(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	c, _ := e.dataPlane(t, "edge-1", true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := c.Watch(ctx, &pb.WatchRequest{Version: strings.Repeat("v", 10_000) + "\x00\n\x1b[31m",
		Hostname: strings.Repeat("h", 1000) + "\n", StreamPorts: strings.Repeat("9", 5000)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recv(); err != nil {
		t.Fatal(err)
	}
	e.locked(func(d *fakeDataPlanes) {
		o := d.opened[0]
		bounded := func(v string, n int) bool {
			return len(v) <= n && !strings.ContainsFunc(v, unicode.IsControl)
		}
		if !bounded(o.Version, 128) || !bounded(o.Hostname, 255) || !bounded(o.StreamPorts, 1024) {
			t.Fatalf("kept %d, %d, %d bytes", len(o.Version), len(o.Hostname), len(o.StreamPorts))
		}
	})
}

func TestAStreamLostByTheRegistryIsEnded(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	c, _ := e.dataPlane(t, "edge-1", true)
	stream := watch(t, c)
	snap, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	e.inst.mu.Lock()
	e.inst.expired = []uuid.UUID{uuid.MustParse(snap.Stream)}
	e.inst.mu.Unlock()
	e.presence.Every = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go e.presence.Run(ctx)
	if _, err := stream.Recv(); status.Code(err) != codes.Unavailable {
		t.Fatalf("want Unavailable, got %v", err)
	}
	e.locked(func(d *fakeDataPlanes) {
		if !slices.Contains(d.events, "close "+snap.Stream) {
			t.Fatalf("events %v", d.events)
		}
	})
}

func TestALostInstanceComesBackAsANewOneAndEndsItsStreams(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	c, _ := e.dataPlane(t, "edge-1", true)
	stream := watch(t, c)
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	before := e.presence.Instance()
	e.inst.mu.Lock()
	e.inst.dead = 1
	e.inst.mu.Unlock()
	e.presence.Every = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go e.presence.Run(ctx)
	if _, err := stream.Recv(); status.Code(err) != codes.Unavailable {
		t.Fatalf("want Unavailable, got %v", err)
	}
	after := e.presence.Instance()
	if after == before {
		t.Fatal("the instance kept its id")
	}
	e.inst.mu.Lock()
	n := len(e.inst.registered)
	last := e.inst.registered[n-1]
	e.inst.mu.Unlock()
	if n != 2 || last.ID != after || !slices.Contains(last.Capabilities, CapabilityBindingFilter) {
		t.Fatalf("registered %d, last %+v", n, last)
	}
	if _, err := watch(t, c).Recv(); err != nil {
		t.Fatal(err)
	}
	e.locked(func(d *fakeDataPlanes) {
		if got := d.opens[len(d.opens)-1].Instance; got != after {
			t.Fatalf("opened on %s, want %s", got, after)
		}
	})
}

func TestEndingAWatchClosesItsStream(t *testing.T) {
	e := start(t)
	e.src.set(e.envID, 4)
	c, _ := e.dataPlane(t, "edge-1", true)
	ctx, cancel := context.WithCancel(context.Background())
	s, err := c.Watch(ctx, &pb.WatchRequest{})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := s.Recv()
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	within(t, 2*time.Second, func() bool {
		closed := false
		e.locked(func(d *fakeDataPlanes) { closed = slices.Contains(d.events, "close "+snap.Stream) })
		return closed
	}, "the stream was never closed")
}

func TestStoppingThePresenceStopsItsInstance(t *testing.T) {
	e := start(t)
	if err := e.presence.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.inst.mu.Lock()
	defer e.inst.mu.Unlock()
	if !slices.Equal(e.inst.stopped, []uuid.UUID{e.presence.Instance()}) {
		t.Fatalf("stopped %v", e.inst.stopped)
	}
}

func TestThePresenceSweepsTheHistory(t *testing.T) {
	e := start(t)
	e.presence.Every, e.presence.SweepEvery = 10*time.Millisecond, 20*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go e.presence.Run(ctx)
	within(t, 2*time.Second, func() bool {
		e.inst.mu.Lock()
		defer e.inst.mu.Unlock()
		return e.inst.sweeps >= 2 && e.inst.beats >= 2
	}, "no sweep")
}
