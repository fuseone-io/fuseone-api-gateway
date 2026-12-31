// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fuseone/api-gateway/internal/controlplane/pb"
	"github.com/fuseone/api-gateway/internal/repository"
)

func reviewACK(m *pb.ConfigSnapshot) *pb.ApplyReport {
	return &pb.ApplyReport{Stream: m.Stream, Serving: m.Revision, ConfirmedAccessGeneration: m.AccessGeneration}
}

func TestReviewLeaseNoRenewalOfUnusableVariant(t *testing.T) {
	for _, when := range []string{"before send", "after ACK", "oversize after ACK", "different bytes after ACK"} {
		t.Run(when, func(t *testing.T) {
			e, fp := startPlans(t, func(s *Server) { s.MaxVariantBytes = 1024 })
			v := variantAt(7, 3)
			v.Complete = when != "before send"
			fp.set(v)
			c, _ := e.dataPlane(t, "edge", true)
			stream, _ := watchPlans(t, c)
			msgs := messages(t, stream)
			first := nextMsg(t, msgs, "snapshot")
			if (first.Lease != nil) != v.Complete {
				t.Fatal("unexpected first lease")
			}
			if err := confirm(t, c, reviewACK(first)); err != nil {
				t.Fatal(err)
			}
			if when == "oversize after ACK" {
				v.JSON = []byte(`{"routes":[],"consumers":[],"large":"` + strings.Repeat("x", 1024) + `"}`)
			} else if when == "different bytes after ACK" {
				v.JSON = []byte(`{"routes":[{"id":"changed"}],"consumers":[]}`)
			} else {
				v.Complete = false
			}
			fp.set(v)
			noMsg(t, msgs, 250*time.Millisecond, "renewed a variant that no longer qualifies")
		})
	}
}

// A snapshot sent without a lease must get a fresh grant before any renewal.
func TestReviewLeaseRecoversWithFullSnapshot(t *testing.T) {
	e, fp := startPlans(t, nil)
	v := variantAt(7, 3)
	fp.set(v)
	st := v.State
	st.WindowAccepted = false
	fp.setState(st)
	c, _ := e.dataPlane(t, "edge", true)
	stream, _ := watchPlans(t, c)
	msgs := messages(t, stream)
	first := nextMsg(t, msgs, "snapshot")
	if first.Lease != nil {
		t.Fatal("unexpected first lease")
	}
	if err := confirm(t, c, reviewACK(first)); err != nil {
		t.Fatal(err)
	}
	fp.set(v)
	m := nextMsg(t, msgs, "recovery")
	if m.Lease == nil || m.LeaseRenewal != nil || len(m.Config) == 0 {
		t.Fatal("recovery needs a full snapshot with an initial lease")
	}
	noMsg(t, msgs, 200*time.Millisecond, "renewed before the new confirmation")
}

func TestReviewLeaseRowReplacementRequiresNewStream(t *testing.T) {
	e, fp := startPlans(t, nil)
	v := variantAt(7, 3)
	fp.set(v)
	c, _ := e.dataPlane(t, "edge", true)
	stream, _ := watchPlans(t, c)
	first, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	delayed := reviewACK(first)
	v.State.Incarnation = uuid.New()
	fp.set(v)
	if err := e.hub.Changed(t.Context(), e.envID); err != nil {
		t.Fatal(err)
	}
	if m, err := stream.Recv(); err == nil {
		if err := confirm(t, c, delayed); err != nil {
			t.Fatal(err)
		}
		r, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		t.Fatalf("same stream %v, old ACK obtained a renewal %v", m.Stream == first.Stream, r.LeaseRenewal != nil)
	} else if status.Code(err) != codes.Unavailable {
		t.Fatalf("on recovery: %v", err)
	}
	next, _ := watchPlans(t, c)
	m, err := next.Recv()
	if err != nil || m.Stream == first.Stream || m.Lease == nil || len(m.Config) == 0 {
		t.Fatalf("new stream: %v", err)
	}
	if err := confirm(t, c, delayed); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("old report: %v", err)
	}
	noMsg(t, messages(t, next), 200*time.Millisecond, "old confirmation reused")
}

// Move the authoritative state during the registration check, after the
// stream took its turn. A state read before that point is already stale.
type reviewRegistry struct {
	DataPlanes
	move  atomic.Bool
	plans *fakePlans
}

func (r *reviewRegistry) BySerial(ctx context.Context, serial string) (*repository.DataPlane, error) {
	dp, err := r.DataPlanes.BySerial(ctx, serial)
	if r.move.Swap(false) {
		st := grantable(7, 3)
		st.Desired++
		r.plans.setState(st)
	}
	return dp, err
}

func TestReviewLeaseRevalidatesRenewalUnderTurn(t *testing.T) {
	reg := &reviewRegistry{}
	e, fp := startPlans(t, func(s *Server) {
		reg.DataPlanes = s.dps
		reg.plans = s.Plans.(*fakePlans)
		s.dps = reg
	})
	fp.set(variantAt(7, 3))
	c, _ := e.dataPlane(t, "edge", true)
	stream, _ := watchPlans(t, c)
	msgs := messages(t, stream)
	first := nextMsg(t, msgs, "snapshot")
	if err := confirm(t, c, reviewACK(first)); err != nil {
		t.Fatal(err)
	}
	reg.move.Store(true)
	within(t, time.Second, func() bool { return !reg.move.Load() }, "no renewal attempted")
	noMsg(t, msgs, 200*time.Millisecond, "state moved while waiting")
}

type reviewEndDuringRead struct {
	PlanSource
	kick func()
}

func (r *reviewEndDuringRead) LeaseState(ctx context.Context, env uuid.UUID) (repository.LeaseState, error) {
	r.kick()
	return r.PlanSource.LeaseState(ctx, env)
}

func TestReviewLeaseNoDeliveryAfterKickDuringRead(t *testing.T) {
	hook := &reviewEndDuringRead{}
	e, fp := startPlans(t, func(s *Server) { hook.PlanSource = s.Plans; s.Plans = hook })
	fp.set(variantAt(7, 3))
	c, serial := e.dataPlane(t, "edge", true)
	hook.kick = func() { e.hub.Kick([]string{serial}) }
	stream, _ := watchPlans(t, c)
	if m, err := stream.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("got snapshot %v, error %v", m != nil, err)
	}
}

type reviewReports struct{ Streams }

func (r reviewReports) Report(ctx context.Context, rep repository.StreamReport) (bool, error) {
	if rep.Applied.Refused != 0 {
		return false, errors.New("registry unavailable")
	}
	return r.Streams.Report(ctx, rep)
}

func TestReviewLeaseErrorsWithdrawConfirmation(t *testing.T) {
	for _, why := range []string{"report failed", "error field", "truncated warnings", "invalid revision"} {
		t.Run(why, func(t *testing.T) {
			e, fp := startPlans(t, func(s *Server) { s.streams = reviewReports{s.streams} })
			fp.set(variantAt(7, 3))
			c, _ := e.dataPlane(t, "edge", true)
			stream, _ := watchPlans(t, c)
			msgs := messages(t, stream)
			first := nextMsg(t, msgs, "snapshot")
			if err := confirm(t, c, reviewACK(first)); err != nil {
				t.Fatal(err)
			}
			if m := nextMsg(t, msgs, "positive control"); m.LeaseRenewal == nil {
				t.Fatal("expected renewal")
			}
			report := reviewACK(first)
			switch why {
			case "report failed":
				report.Refused = first.Revision
			case "invalid revision":
				report.Serving = math.MaxUint64
			case "error field":
				report.Error = "invalid protection"
			case "truncated warnings":
				for range 50 {
					report.Errors = append(report.Errors, "route r: unavailable")
				}
			}
			err := confirm(t, c, report)
			if why == "report failed" {
				if status.Code(err) != codes.Unavailable {
					t.Fatalf("report: %v", err)
				}
			} else if why == "invalid revision" {
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("report: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			noMsg(t, msgs, 200*time.Millisecond, "renewal after a bad report")
		})
	}
}
