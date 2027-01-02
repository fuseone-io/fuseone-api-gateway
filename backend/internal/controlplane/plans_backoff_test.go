// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

// An environment whose projection is over the budget is projected again
// on a bounded exponential wait, with a random part of each replica's own,
// and at once when what it is made from changes. Every other environment
// and error is projected every round, as before.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/repository"
)

type budgetStore struct {
	mu      sync.Mutex
	pending []uuid.UUID
	over    map[uuid.UUID]bool
	input   map[uuid.UUID][2]int64
	calls   map[uuid.UUID]int
	other   error
}

func (s *budgetStore) PendingProjections(context.Context) ([]uuid.UUID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]uuid.UUID(nil), s.pending...), nil
}

func (s *budgetStore) Project(_ context.Context, env uuid.UUID) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[env]++
	switch {
	case s.over[env]:
		return 0, fmt.Errorf("%w: at least 33554433 bytes", repository.ErrProjectionTooLarge)
	case s.other != nil:
		return 0, s.other
	}
	return 1, nil
}

func (s *budgetStore) ProjectionInput(_ context.Context, env uuid.UUID) (int64, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := s.input[env]
	return in[0], in[1], nil
}

func (s *budgetStore) SnapshotCapacity(context.Context, uuid.UUID) (repository.SnapshotCapacity, error) {
	return repository.SnapshotCapacity{}, nil
}

func (s *budgetStore) count(env uuid.UUID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[env]
}

func TestAProjectionOverTheBudgetIsRetriedOnABoundedExponentialWait(t *testing.T) {
	over, fine := uuid.New(), uuid.New()
	store := &budgetStore{pending: []uuid.UUID{over, fine}, over: map[uuid.UUID]bool{over: true},
		input: map[uuid.UUID][2]int64{}, calls: map[uuid.UUID]int{}}
	p := NewPlanProjector(store, time.Second, zap.NewNop())
	now := time.Unix(1000, 0)
	p.now = func() time.Time { return now }
	p.jitter = func(d time.Duration) time.Duration { return d } // the longest wait

	// Rounds every second for ten minutes: 1, 2, 4 … 60 s.
	var at []time.Duration
	for i := range 600 {
		now = time.Unix(1000, 0).Add(time.Duration(i) * time.Second)
		before := store.count(over)
		p.once(context.Background())
		if store.count(over) > before {
			at = append(at, time.Duration(i)*time.Second)
		}
	}
	want := []time.Duration{0, 1, 3, 7, 15, 31, 63, 123, 183, 243, 303, 363, 423, 483, 543}
	for i := range want {
		want[i] *= time.Second
	}
	if fmt.Sprint(at) != fmt.Sprint(want) {
		t.Fatalf("tried at %v, want %v", at, want)
	}
	if store.count(fine) != 600 {
		t.Fatalf("the other environment projected %d times in 600 rounds", store.count(fine))
	}

	// A write to it: at once, and the wait starts over.
	store.mu.Lock()
	store.input[over] = [2]int64{2, 0}
	store.mu.Unlock()
	before := store.count(over)
	// Rounds a second apart after the change: tried at once, then after
	// 1 s, then not before 2 s more.
	var tries []int
	for range 3 {
		now = now.Add(time.Second)
		p.once(context.Background())
		tries = append(tries, store.count(over)-before)
	}
	if fmt.Sprint(tries) != "[1 2 2]" {
		t.Fatalf("after a change: %v", tries)
	}
}

func TestEachReplicaWaitsItsOwnRandomPart(t *testing.T) {
	store := &budgetStore{input: map[uuid.UUID][2]int64{}, calls: map[uuid.UUID]int{}}
	p := NewPlanProjector(store, time.Second, zap.NewNop())
	seen := map[time.Duration]bool{}
	for range 50 {
		d := p.jitter(8 * time.Second)
		if d < 4*time.Second || d > 8*time.Second {
			t.Fatalf("a wait of %v for 8s", d)
		}
		seen[d] = true
	}
	if len(seen) < 10 {
		t.Fatalf("%d distinct waits in 50", len(seen))
	}
}

func TestOtherProjectionFailuresAreRetriedEveryRound(t *testing.T) {
	env := uuid.New()
	store := &budgetStore{pending: []uuid.UUID{env}, over: map[uuid.UUID]bool{},
		input: map[uuid.UUID][2]int64{}, calls: map[uuid.UUID]int{}, other: repository.ErrProjectionBusy}
	p := NewPlanProjector(store, time.Second, zap.NewNop())
	for range 10 {
		p.once(context.Background())
	}
	if store.count(env) != 10 {
		t.Fatalf("%d tries in 10 rounds", store.count(env))
	}
}

// A plans message over the size a data plane takes is not read again for
// every notice of the same configuration: the environment waits, as a
// projection over its budget does, and any change is read at once.
func TestAMessageOverTheBudgetIsReadAgainOnlyAfterAWait(t *testing.T) {
	e, fp := startPlans(t, func(s *Server) { s.MaxVariantBytes = 400 })
	fp.set(variantAt(7, 3))
	c, _ := e.dataPlane(t, "edge-1", true)
	stream, _ := watchPlans(t, c)
	msgs := messages(t, stream)
	if m := nextMsg(t, msgs, "first"); m.Revision != 7 {
		t.Fatalf("got %v", m)
	}
	big := variantAt(8, 4)
	big.JSON = []byte(`{"routes":[],"consumers":[],"plan_manifests":[{"id":"a","g":4,"pad":"` +
		strings.Repeat("x", 500) + `"}],"plans":[],"plan_access":[]}`)
	fp.set(big)
	before := fp.reads()
	for range 20 {
		_ = e.hub.Changed(context.Background(), e.envID)
		time.Sleep(10 * time.Millisecond)
	}
	if n := fp.reads() - before; n > 2 {
		t.Fatalf("the same oversized configuration read %d times for 20 notices", n)
	}
	// Another revision: read at once, and sent.
	fp.set(variantAt(9, 5))
	_ = e.hub.Changed(context.Background(), e.envID)
	var m *pb.ConfigSnapshot
	for m = nextMsg(t, msgs, "the next revision"); m.LeaseRenewal != nil; m = nextMsg(t, msgs, "the next revision") {
	}
	if m.Revision != 9 {
		t.Fatalf("got %v", m)
	}
}
