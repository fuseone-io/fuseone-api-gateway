// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
)

type viewFunc func(context.Context, uuid.UUID) (*repository.CapabilityView, error)

func (read viewFunc) Capabilities(ctx context.Context, env uuid.UUID) (*repository.CapabilityView, error) {
	return read(ctx, env)
}

// The capability view confirms the current revision. A second rotation
// may have replaced the first key by the time this revision is applied.
func TestPortalConfirmationBelongsToTheKeyIssued(t *testing.T) {
	s := newPortalSetup(t)
	sub := s.approved(s.ana)
	other := *s.svc
	replies := newObserver()
	replies.set(s.staging, ok())
	replies.set(s.prod, ok())
	other.WithCapabilities(replies, time.Second, time.Millisecond)
	var newer *IssuedKey
	s.svc.WithCapabilities(viewFunc(func(ctx context.Context, env uuid.UUID) (*repository.CapabilityView, error) {
		if newer == nil {
			// Interleave the two calls deterministically after the first
			// reconciliation, without timers or a second goroutine.
			var err error
			newer, err = other.IssueKey(ctx, sub.ID, s.ana)
			if err != nil {
				t.Fatal(err)
			}
		}
		return &repository.CapabilityView{State: repository.StateOK}, nil
	}), 3*time.Second, time.Millisecond)
	first := s.issue(sub, s.ana)
	if newer == nil || first.Key == "" || first.Key == newer.Key || len(s.holders(first.Key)) != 0 || len(s.holders(newer.Key)) != 2 {
		t.Fatal("expected only the second key to remain configured in both environments")
	}
	if newer.Pending != 0 || newer.Unconfirmed != 0 || first.Pending != 0 || first.Unconfirmed != 2 {
		t.Fatalf("first pending/unconfirmed = %d/%d, second = %d/%d, want 0/2 and 0/0", first.Pending, first.Unconfirmed, newer.Pending, newer.Unconfirmed)
	}
}

// A read can finish just as the deadline expires. Never count a result
// returned after that point or start another read with an expired context.
func TestPortalConfirmationStopsAtTheDeadline(t *testing.T) {
	s := newPortalSetup(t)
	sub := s.approved(s.ana)
	calls := 0
	s.svc.WithCapabilities(viewFunc(func(ctx context.Context, _ uuid.UUID) (*repository.CapabilityView, error) {
		calls++
		<-ctx.Done()
		return &repository.CapabilityView{State: repository.StateOK}, nil
	}), 25*time.Millisecond, time.Millisecond)
	k := s.issue(sub, s.ana)
	if k.Pending != 0 || k.Unconfirmed != 2 || calls != 1 || len(s.holders(k.Key)) != 2 {
		t.Fatalf("pending=%d unconfirmed=%d reads=%d, want 0, 2 and 1", k.Pending, k.Unconfirmed, calls)
	}
}

// A timeout on a later read must not erase earlier valid confirmations.
func TestPortalConfirmationPreservesProgressAtTheDeadline(t *testing.T) {
	s := newPortalSetup(t)
	sub := s.approved(s.ana)
	calls := 0
	s.svc.WithCapabilities(viewFunc(func(ctx context.Context, _ uuid.UUID) (*repository.CapabilityView, error) {
		calls++
		if calls != 1 {
			<-ctx.Done()
		}
		return &repository.CapabilityView{State: repository.StateOK}, nil
	}), 200*time.Millisecond, time.Millisecond)
	k := s.issue(sub, s.ana)
	if k.Pending != 0 || k.Unconfirmed != 1 || calls != 2 || len(s.holders(k.Key)) != 2 {
		t.Fatalf("pending=%d unconfirmed=%d reads=%d, want 0, 1 and 2", k.Pending, k.Unconfirmed, calls)
	}
}
