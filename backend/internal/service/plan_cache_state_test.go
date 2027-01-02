// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"errors"
	"slices"
	"testing"

	"github.com/fuseone/api-gateway/internal/repository"
)

var safeStart = []string{repository.CapabilityAPIPlans, repository.CapabilityCacheStartRefuse}

// A gateway takes an adhered API's traffic only if it refuses to start
// from its cache without the control plane: a start offline has no view
// of what the cache is worth. Each stream tells it again.
func TestAGatewayThatMayStartOfflineHoldsTheAdhesion(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	f.adhere(api)
	target := f.status(api.ID).TargetRevision
	s := newStatusStreams(f)
	a, as := s.open("edge-a", repository.CapabilityAPIPlans)
	s.serve(a, as, target, target)
	if st := f.status(api.ID); st.State != repository.AdhesionTransition ||
		!slices.Equal(reasons(st), []string{"edge-a:" + repository.WaitOfflineStart}) {
		t.Fatalf("status %s %v", st.State, reasons(st))
	}
	f.must(s.streams.Close(f.ctx, as))
	b, bs := s.open("edge-b", safeStart...)
	s.serve(b, bs, target, target)
	if st := f.status(api.ID); st.State != repository.AdhesionActive {
		t.Fatalf("status %s %v", st.State, reasons(st))
	}
}

// A gateway that reports an earlier configuration left in its cache is
// degraded and waited for, though it confirmed before; a clean report of
// what it serves makes it eligible again.
func TestAnUnsafeCacheWithdrawsTheConfirmationUntilItIsConfirmedAgain(t *testing.T) {
	f := newBindingFixture(t)
	api := f.api(`[]`)
	f.adhere(api)
	target := f.status(api.ID).TargetRevision
	s := newStatusStreams(f)
	a, as := s.open("edge-a", safeStart...)
	s.serve(a, as, target, target)
	if st := f.status(api.ID); st.State != repository.AdhesionActive {
		t.Fatalf("before: %s %v", st.State, reasons(st))
	}
	view := func() repository.StreamView {
		t.Helper()
		v, err := s.streams.Capabilities(f.ctx, f.env)
		f.must(err)
		if len(v.DataPlanes) != 1 || len(v.DataPlanes[0].Streams) != 1 {
			t.Fatalf("view %+v", v)
		}
		return v.DataPlanes[0].Streams[0]
	}
	// What the control plane records of such a report: no lease confirmed.
	_, err := s.streams.Report(f.ctx, repository.StreamReport{Stream: as, DataPlane: a, Environment: f.env,
		Instance: s.instance, WithID: true, Applied: repository.Applied{Serving: target,
			Errors: []string{repository.CacheErrorPrefix + " an earlier configuration remains"}}})
	f.must(err)
	if st := f.status(api.ID); st.State != repository.AdhesionTransition ||
		!slices.Equal(reasons(st), []string{"edge-a:" + repository.WaitCacheUnsafe}) {
		t.Fatalf("with the cache error: %s %v", st.State, reasons(st))
	}
	if v := view(); v.State != repository.StateDegraded || v.Reason != repository.ReasonCacheUnsafe {
		t.Fatalf("view with the cache error: %+v", v)
	}
	s.serve(a, as, target, target)
	if st := f.status(api.ID); st.State != repository.AdhesionActive {
		t.Fatalf("recovered: %s %v", st.State, reasons(st))
	}
	if v := view(); v.State != repository.StateOK {
		t.Fatalf("view recovered: %+v", v)
	}
}

// The activation is held by a connected gateway that enforces plans but
// may start offline from its cache.
func TestTheActivationNeedsGatewaysThatRefuseToStartOffline(t *testing.T) {
	f := newAdhesionFixture(t, true)
	first := f.api(`[]`)
	s := newStatusStreams(f)
	_, st := s.open("serve-gw", repository.CapabilityAPIPlans)
	confirmed := PlansActivation{Allowed: true, Confirmed: true}
	_, _, err := f.svc.AdhereChecked(f.ctx, first.ID, f.env, &f.admin, confirmed)
	var notReady *GatewaysNotReadyError
	if !errors.As(err, &notReady) || len(notReady.Waiting) != 1 ||
		notReady.Waiting[0] != (repository.AdhesionWait{DataPlane: "serve-gw", Reason: repository.WaitOfflineStart}) {
		t.Fatalf("activation beside a gateway that may start offline: %v", err)
	}
	f.must(s.streams.Close(f.ctx, st))
	s.open("refuse-gw", safeStart...)
	if _, activated, err := f.svc.AdhereChecked(f.ctx, first.ID, f.env, &f.admin, confirmed); err != nil || !activated {
		t.Fatalf("activation: %v, activated %v", err, activated)
	}
}
