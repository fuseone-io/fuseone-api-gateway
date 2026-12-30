// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
)

// fakeObserver answers the capability view of each environment, in turn
// from its list (the last one again once the list is exhausted).
type fakeObserver struct {
	mu      sync.Mutex
	answers map[uuid.UUID][]observed
	asked   map[uuid.UUID]int
	block   bool
}

type observed struct {
	state string
	err   error
}

func newObserver() *fakeObserver {
	return &fakeObserver{answers: map[uuid.UUID][]observed{}, asked: map[uuid.UUID]int{}}
}

func (f *fakeObserver) set(env uuid.UUID, answers ...observed) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[env] = answers
}

func (f *fakeObserver) Capabilities(ctx context.Context, env uuid.UUID) (*repository.CapabilityView, error) {
	f.mu.Lock()
	n := f.asked[env]
	f.asked[env]++
	answers, block := f.answers[env], f.block
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if len(answers) == 0 {
		return nil, errors.New("no answer for this environment")
	}
	a := answers[min(n, len(answers)-1)]
	if a.err != nil {
		return nil, a.err
	}
	return &repository.CapabilityView{State: a.state}, nil
}

func (f *fakeObserver) environments() []uuid.UUID {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []uuid.UUID
	for env := range f.asked {
		out = append(out, env)
	}
	return out
}

func (s *portalSetup) observed(wait time.Duration) *fakeObserver {
	o := newObserver()
	s.svc.WithCapabilities(o, wait, time.Millisecond)
	return o
}

func ok() observed                  { return observed{state: repository.StateOK} }
func inState(state string) observed { return observed{state: state} }

// Every state but ok leaves the environment unconfirmed: the key was
// written there, the gateway has not been seen applying it.
func TestAnIssuedKeyCountsTheEnvironmentsWhereItIsNotConfirmed(t *testing.T) {
	for _, state := range []string{repository.StatePending, repository.StateDegraded, repository.StateUnknown, repository.StateNone} {
		t.Run(state, func(t *testing.T) {
			s := newPortalSetup(t)
			o := s.observed(20 * time.Millisecond)
			o.set(s.staging, ok())
			o.set(s.prod, inState(state))
			k := s.issue(s.approved(s.ana), s.ana)
			if k.Pending != 0 || k.Unconfirmed != 1 {
				t.Fatalf("pending %d, unconfirmed %d, want 0 and 1", k.Pending, k.Unconfirmed)
			}
		})
	}
}

func TestAKeyConfirmedEverywhereIsNotFlagged(t *testing.T) {
	s := newPortalSetup(t)
	o := s.observed(time.Second)
	o.set(s.staging, ok())
	o.set(s.prod, ok())
	start := time.Now()
	k := s.issue(s.approved(s.ana), s.ana)
	if k.Pending != 0 || k.Unconfirmed != 0 {
		t.Fatalf("pending %d, unconfirmed %d", k.Pending, k.Unconfirmed)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("waited %s for environments already confirmed", time.Since(start))
	}
}

// A confirmation that arrives within the wait clears the environment.
func TestAConfirmationWithinTheWaitIsTaken(t *testing.T) {
	s := newPortalSetup(t)
	o := s.observed(time.Second)
	o.set(s.staging, inState(repository.StatePending), inState(repository.StatePending), ok())
	o.set(s.prod, ok())
	k := s.issue(s.approved(s.ana), s.ana)
	if k.Unconfirmed != 0 {
		t.Fatalf("unconfirmed %d after staging confirmed", k.Unconfirmed)
	}
}

// Where the consumer could not be written is pending alone, and where it
// is removed (the default environment: the API is not published there) is
// neither: only the environments that took the key are observed.
func TestNoEnvironmentIsCountedTwiceOrForARemoval(t *testing.T) {
	s := newPortalSetup(t)
	o := s.observed(20 * time.Millisecond)
	o.set(s.staging, inState(repository.StateUnknown))
	o.set(s.prod, inState(repository.StateUnknown))
	o.set(s.def, inState(repository.StateUnknown))
	sub := s.approved(s.ana)
	s.clients[s.prod] = s.refusingConsumerWrites(s.prod)
	k := s.issue(sub, s.ana)
	if k.Pending != 1 || k.Unconfirmed != 1 {
		t.Fatalf("pending %d, unconfirmed %d, want 1 and 1", k.Pending, k.Unconfirmed)
	}
	if got := o.environments(); !slices.Equal(got, []uuid.UUID{s.staging}) {
		t.Fatalf("observed %v, want staging alone", got)
	}
}

// An unpublished API's consumer is taken away there: not observed.
func TestAnEnvironmentWhereTheConsumerIsRemovedIsNotObserved(t *testing.T) {
	s := newPortalSetup(t)
	sub := s.approved(s.ana)
	s.issue(sub, s.ana)
	s.poolExec(`DELETE FROM api_deployments WHERE api_definition_id = $1 AND environment_id = $2`, s.api, s.prod)
	o := s.observed(20 * time.Millisecond)
	o.set(s.staging, ok())
	o.set(s.prod, inState(repository.StateUnknown))
	k := s.issue(sub, s.ana)
	if k.Pending != 0 || k.Unconfirmed != 0 {
		t.Fatalf("pending %d, unconfirmed %d", k.Pending, k.Unconfirmed)
	}
	if s.consumer(s.prod, sub.ConsumerUsername) != nil {
		t.Fatal("the consumer stayed where the API is no longer published")
	}
	if got := o.environments(); !slices.Equal(got, []uuid.UUID{s.staging}) {
		t.Fatalf("observed %v, want staging alone", got)
	}
}

// The view failing, or not answering in time, is no confirmation, and
// never costs the developer the key: it is answered once, as issued.
func TestAnUnobservableViewStillAnswersTheKey(t *testing.T) {
	t.Run("error", func(t *testing.T) {
		s := newPortalSetup(t)
		o := s.observed(20 * time.Millisecond)
		o.set(s.staging, observed{err: errors.New("registry down")})
		o.set(s.prod, ok())
		k := s.issue(s.approved(s.ana), s.ana)
		if k.Unconfirmed != 1 || k.Key == "" || s.holders(k.Key) == nil {
			t.Fatalf("unconfirmed %d, key present %t, holders %d", k.Unconfirmed, k.Key != "", len(s.holders(k.Key)))
		}
	})
	t.Run("timeout", func(t *testing.T) {
		s := newPortalSetup(t)
		o := s.observed(100 * time.Millisecond)
		o.block = true
		start := time.Now()
		k := s.issue(s.approved(s.ana), s.ana)
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("the wait is not bounded: %s", elapsed)
		}
		if k.Unconfirmed != 2 || len(s.holders(k.Key)) != 2 {
			t.Fatalf("unconfirmed %d, held by %v", k.Unconfirmed, s.holders(k.Key))
		}
	})
	t.Run("no view", func(t *testing.T) {
		s := newPortalSetup(t)
		k := s.issue(s.approved(s.ana), s.ana)
		if k.Unconfirmed != 2 {
			t.Fatalf("unconfirmed %d without a view, want 2", k.Unconfirmed)
		}
	})
}

// Only the developer's answer waits for the view: the worker does not.
func TestTheWorkerDoesNotObserve(t *testing.T) {
	s := newPortalSetup(t)
	o := s.observed(time.Second)
	sub := s.approved(s.ana)
	s.clients[s.prod] = failingClient()
	o.set(s.staging, ok())
	s.issue(sub, s.ana)
	asked := len(o.environments())
	s.poolExec(`UPDATE portal_credentials SET dirty = TRUE WHERE subscription_id = $1`, sub.ID)
	if err := s.svc.RetryReleases(context.Background()); err != nil {
		t.Fatal(err)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.asked) != asked || o.asked[s.staging] != 1 {
		t.Fatalf("the worker asked the view: %v", o.asked)
	}
}
