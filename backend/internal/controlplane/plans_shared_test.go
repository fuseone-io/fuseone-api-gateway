// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
)

// countingPlans is a plans source that counts its variant reads. Each read
// takes hold, and returns the state then current with a fresh clock.
type countingPlans struct {
	mu     sync.Mutex
	state  repository.LeaseState
	fail   error
	hold   time.Duration
	reads  atomic.Int64
	leases atomic.Int64
}

func (c *countingPlans) current() repository.LeaseState {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.state
	st.Now = time.Now()
	return st
}

func (c *countingPlans) set(f func(*repository.LeaseState)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(&c.state)
}

func (c *countingPlans) PlanVariant(ctx context.Context, env uuid.UUID) (repository.PlanVariant, error) {
	c.reads.Add(1)
	st := c.current()
	time.Sleep(c.hold)
	c.mu.Lock()
	fail := c.fail
	c.mu.Unlock()
	if fail != nil {
		return repository.PlanVariant{}, fail
	}
	body, _ := json.Marshal(map[string]any{"revision": st.ConfigRevision, "generation": st.Materialized})
	return repository.PlanVariant{Revision: st.ConfigRevision, JSON: body, State: st, Complete: true}, nil
}

func (c *countingPlans) LeaseState(ctx context.Context, env uuid.UUID) (repository.LeaseState, error) {
	c.leases.Add(1)
	return c.current(), nil
}

func sharedGrantable() repository.LeaseState {
	return repository.LeaseState{HasRevision: true, ConfigRevision: 7, HasGeneration: true, Desired: 3, Materialized: 3,
		Incarnation: uuid.New(), WindowSeconds: 900, WindowAccepted: true}
}

// The streams of an environment notified together read its variant once,
// even when the read takes longer than the freshness.
func TestStreamsOfAnEnvironmentShareOneVariantRead(t *testing.T) {
	src := &countingPlans{state: sharedGrantable(), hold: 50 * time.Millisecond}
	shared := SharedPlans(src, 10*time.Millisecond)
	env := uuid.New()
	var wg sync.WaitGroup
	got := make([]repository.PlanVariant, 16)
	errs := make([]error, 16)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = shared.PlanVariant(context.Background(), env)
		}()
	}
	wg.Wait()
	for i := range got {
		if errs[i] != nil || string(got[i].JSON) != string(got[0].JSON) || got[i].Revision != 7 || !got[i].Complete {
			t.Fatalf("stream %d: %v %+v", i, errs[i], got[i])
		}
	}
	if n := src.reads.Load(); n != 1 {
		t.Fatalf("%d variant reads for 16 streams, want 1", n)
	}
	// Another environment is read on its own.
	if _, err := shared.PlanVariant(context.Background(), uuid.New()); err != nil || src.reads.Load() != 2 {
		t.Fatalf("other environment: %v, %d reads", err, src.reads.Load())
	}
}

// A shared variant goes with the state just read: a lease runs from that
// read, never from the older one the bytes came with.
func TestASharedVariantCarriesTheStateJustRead(t *testing.T) {
	src := &countingPlans{state: sharedGrantable()}
	shared := SharedPlans(src, time.Minute)
	env := uuid.New()
	first, err := shared.PlanVariant(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	src.set(func(s *repository.LeaseState) { s.WindowSeconds = 1800 })
	second, err := shared.PlanVariant(context.Background(), env)
	if err != nil || src.reads.Load() != 1 {
		t.Fatalf("%v, %d reads", err, src.reads.Load())
	}
	if !second.State.Now.After(first.State.Now) || second.State.WindowSeconds != 1800 {
		t.Fatalf("state %+v after %+v", second.State, first.State)
	}
}

// Any change of the revision, the generations or the generation row is
// another variant; so is a projection pending.
func TestAVariantIsReadAgainWhenWhatItServesMoves(t *testing.T) {
	changes := map[string]func(*repository.LeaseState){
		"revision":      func(s *repository.LeaseState) { s.ConfigRevision++ },
		"materialized":  func(s *repository.LeaseState) { s.Materialized++; s.Desired++ },
		"desired":       func(s *repository.LeaseState) { s.Desired++ },
		"incarnation":   func(s *repository.LeaseState) { s.Incarnation = uuid.New() },
		"pending":       func(s *repository.LeaseState) { s.NeedsProjection = true },
		"no generation": func(s *repository.LeaseState) { s.HasGeneration = false },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			src := &countingPlans{state: sharedGrantable()}
			shared := SharedPlans(src, time.Minute)
			env := uuid.New()
			if _, err := shared.PlanVariant(context.Background(), env); err != nil {
				t.Fatal(err)
			}
			src.set(change)
			v, err := shared.PlanVariant(context.Background(), env)
			if err != nil || src.reads.Load() != 2 {
				t.Fatalf("%v, %d reads", err, src.reads.Load())
			}
			if v.Revision != src.current().ConfigRevision || v.State.Incarnation != src.current().Incarnation {
				t.Fatalf("variant %+v", v)
			}
		})
	}
}

// A renewal rests on a full read no older than the freshness: past it the
// variant is read again, even with nothing moved.
func TestASharedVariantIsReadAgainPastItsFreshness(t *testing.T) {
	src := &countingPlans{state: sharedGrantable()}
	shared := SharedPlans(src, 20*time.Millisecond)
	env := uuid.New()
	for range 3 {
		if _, err := shared.PlanVariant(context.Background(), env); err != nil {
			t.Fatal(err)
		}
	}
	if src.reads.Load() != 1 {
		t.Fatalf("%d reads within the freshness", src.reads.Load())
	}
	time.Sleep(30 * time.Millisecond)
	if _, err := shared.PlanVariant(context.Background(), env); err != nil || src.reads.Load() != 2 {
		t.Fatalf("%v, %d reads past the freshness", err, src.reads.Load())
	}
}

// A failed read is not kept: every stream waiting on it gets the error,
// and the next call reads again.
func TestAFailedVariantReadIsNotShared(t *testing.T) {
	boom := errors.New("read failed")
	src := &countingPlans{state: sharedGrantable(), fail: boom, hold: 20 * time.Millisecond}
	shared := SharedPlans(src, time.Minute)
	env := uuid.New()
	var wg sync.WaitGroup
	var failed atomic.Int64
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i) * time.Millisecond)
			if _, err := shared.PlanVariant(context.Background(), env); errors.Is(err, boom) {
				failed.Add(1)
			}
		}()
	}
	wg.Wait()
	if failed.Load() != 4 || src.reads.Load() != 1 {
		t.Fatalf("%d of 4 saw the failure, %d reads", failed.Load(), src.reads.Load())
	}
	src.set(func(*repository.LeaseState) {})
	src.mu.Lock()
	src.fail = nil
	src.mu.Unlock()
	before := src.reads.Load()
	if _, err := shared.PlanVariant(context.Background(), env); err != nil || src.reads.Load() != before+1 {
		t.Fatalf("after the failure: %v, %d reads", err, src.reads.Load()-before)
	}
}

// A stream that gives up waiting for a shared read is not held by it.
func TestAStreamStopsWaitingForASharedReadWithItsContext(t *testing.T) {
	src := &countingPlans{state: sharedGrantable(), hold: 300 * time.Millisecond}
	shared := SharedPlans(src, time.Minute)
	env := uuid.New()
	go shared.PlanVariant(context.Background(), env) //nolint:errcheck // the read the other waits on
	time.Sleep(20 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := shared.PlanVariant(ctx, env); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatal("held by the shared read")
	}
}

// The lease state is always read from the source.
func TestTheLeaseStateIsNotShared(t *testing.T) {
	src := &countingPlans{state: sharedGrantable()}
	shared := SharedPlans(src, time.Minute)
	for range 3 {
		if _, err := shared.LeaseState(context.Background(), uuid.New()); err != nil {
			t.Fatal(err)
		}
	}
	if src.leases.Load() != 3 {
		t.Fatalf("%d lease reads", src.leases.Load())
	}
}

// A read given up by the stream that made it does not fail the streams
// waiting on it: they read for themselves.
func TestAReadGivenUpByItsStreamDoesNotFailTheOthers(t *testing.T) {
	src := &cancellablePlans{countingPlans: countingPlans{state: sharedGrantable(), hold: 100 * time.Millisecond}}
	shared := SharedPlans(src, time.Minute)
	env := uuid.New()
	ctx, cancel := context.WithCancel(context.Background())
	go shared.PlanVariant(ctx, env) //nolint:errcheck // the read given up
	time.Sleep(20 * time.Millisecond)
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	if _, err := shared.PlanVariant(context.Background(), env); err != nil {
		t.Fatalf("waiting stream: %v", err)
	}
	if n := src.reads.Load(); n != 2 {
		t.Fatalf("%d reads, want 2", n)
	}
}

// cancellablePlans ends a variant read when its context ends.
type cancellablePlans struct{ countingPlans }

func (c *cancellablePlans) PlanVariant(ctx context.Context, env uuid.UUID) (repository.PlanVariant, error) {
	c.reads.Add(1)
	select {
	case <-time.After(c.hold):
	case <-ctx.Done():
		return repository.PlanVariant{}, ctx.Err()
	}
	st := c.current()
	return repository.PlanVariant{Revision: st.ConfigRevision, JSON: json.RawMessage(`{}`), State: st, Complete: true}, nil
}
