// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

// A revision published while the access projection is pending: a stream
// that holds a confirmed lease keeps the pair it serves until the new
// configuration, generation and lease can go together, when nothing that
// protects a call changed. Otherwise, or past the longest wait, the
// revision goes without a lease, as before.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/repository"
)

// pendingAt is revision rev published while generation gen+1 is being
// projected: the variant still carries gen, and grants nothing.
func pendingAt(rev, gen int64) repository.PlanVariant {
	v := variantAt(rev, gen)
	v.State.ConfigRevision = rev
	v.State.Desired = gen + 1
	v.Complete = false
	return v
}

// confirmedStream opens a plans stream at (7, 3) and confirms it.
func confirmedStream(t *testing.T, e *env, fp *fakePlans) (<-chan *pb.ConfigSnapshot, *pb.ConfigSnapshot) {
	t.Helper()
	fp.set(variantAt(7, 3))
	c, _ := e.dataPlane(t, "edge-1", true)
	stream, _ := watchPlans(t, c)
	msgs := messages(t, stream)
	first := nextMsg(t, msgs, "first")
	if err := confirm(t, c, &pb.ApplyReport{Serving: 7, ConfirmedAccessGeneration: 3, Stream: first.Stream}); err != nil {
		t.Fatal(err)
	}
	if r := nextMsg(t, msgs, "renewal"); r.LeaseRenewal == nil {
		t.Fatalf("got %v", r)
	}
	return msgs, first
}

// drain takes a renewal already on its way; anything else fails.
func drain(t *testing.T, msgs <-chan *pb.ConfigSnapshot) {
	t.Helper()
	select {
	case m := <-msgs:
		if m != nil && m.LeaseRenewal == nil {
			t.Fatalf("a revision while held: %v", m)
		}
	case <-time.After(100 * time.Millisecond):
	}
}

func TestAPublicationWhileTheProjectionIsPendingWaitsForIt(t *testing.T) {
	e, fp := startPlans(t, nil)
	msgs, _ := confirmedStream(t, e, fp)

	fp.set(pendingAt(8, 3))
	_ = e.hub.Changed(context.Background(), e.envID)
	drain(t, msgs)
	// Neither the revision without a lease nor a renewal of the pair
	// the projection is leaving.
	noMsg(t, msgs, 400*time.Millisecond, "a held revision or a renewal while held")

	// Later writes are folded in: the newest complete one goes, whole.
	fp.set(pendingAt(9, 3))
	_ = e.hub.Changed(context.Background(), e.envID)
	noMsg(t, msgs, 200*time.Millisecond, "a second held revision")
	fp.set(variantAt(10, 4))
	_ = e.hub.Changed(context.Background(), e.envID)
	m := nextMsg(t, msgs, "the converged revision")
	if m.Revision != 10 || m.AccessGeneration != 4 || !strings.Contains(string(m.Config), `"g":4`) {
		t.Fatalf("got %v", m)
	}
	wantLease(t, m.Lease, e.envID, 10, 4, leaseNow)
}

func TestAHeldRevisionGoesWithoutALeaseAfterTheLongestWait(t *testing.T) {
	e, fp := startPlans(t, func(s *Server) { s.MaxHold = 300 * time.Millisecond })
	msgs, _ := confirmedStream(t, e, fp)

	fp.set(pendingAt(8, 3))
	_ = e.hub.Changed(context.Background(), e.envID)
	drain(t, msgs)
	noMsg(t, msgs, 150*time.Millisecond, "the revision before the longest wait")
	m := nextMsg(t, msgs, "the revision after the longest wait")
	if m.Revision != 8 || m.Lease != nil || m.LeaseRenewal != nil {
		t.Fatalf("got %v", m)
	}
}

func TestARevisionThatChangesTheProtectionIsNotHeld(t *testing.T) {
	e, fp := startPlans(t, nil)
	msgs, _ := confirmedStream(t, e, fp)

	// Another API's adhesion, a path under plans, a restriction: what
	// protects a call moved, so the pair served cannot stand for it.
	v := pendingAt(8, 3)
	v.Protection[0] = 1
	fp.set(v)
	_ = e.hub.Changed(context.Background(), e.envID)
	var m *pb.ConfigSnapshot
	for m = nextMsg(t, msgs, "the revision"); m.LeaseRenewal != nil; m = nextMsg(t, msgs, "the revision") {
	}
	if m.Revision != 8 || m.Lease != nil {
		t.Fatalf("got %v", m)
	}
}

func TestANewGenerationNotYetGrantableIsNotHeld(t *testing.T) {
	e, fp := startPlans(t, nil)
	msgs, _ := confirmedStream(t, e, fp)

	// The plan kinds moved (a materialized generation the lease state
	// does not grant yet): the pair served is of an earlier set.
	v := pendingAt(8, 4)
	v.State.Desired = 5
	fp.set(v)
	_ = e.hub.Changed(context.Background(), e.envID)
	var m *pb.ConfigSnapshot
	for m = nextMsg(t, msgs, "the revision"); m.LeaseRenewal != nil; m = nextMsg(t, msgs, "the revision") {
	}
	if m.Revision != 8 || m.AccessGeneration != 4 || m.Lease != nil {
		t.Fatalf("got %v", m)
	}
}

func TestAStreamWithoutAConfirmedLeaseIsNotHeld(t *testing.T) {
	e, fp := startPlans(t, nil)
	fp.set(variantAt(7, 3))
	c, _ := e.dataPlane(t, "edge-1", true)
	stream, _ := watchPlans(t, c)
	msgs := messages(t, stream)
	if first := nextMsg(t, msgs, "first"); first.Lease == nil {
		t.Fatalf("got %v", first)
	}
	// Sent a lease, never confirmed it: nothing of its own to stand on.
	fp.set(pendingAt(8, 3))
	_ = e.hub.Changed(context.Background(), e.envID)
	m := nextMsg(t, msgs, "the revision")
	if m.Revision != 8 || m.Lease != nil {
		t.Fatalf("got %v", m)
	}
}
