// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
)

// The states, as the console reads them, of streams and data planes, from
// what the registry holds at one instant.

var capNow = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

func rev(n int64) *int64 { return &n }

// confirmedStream is a live stream of dp that confirmed revision 5 by its
// id, recorded 10 s ago.
func confirmedStream(dp uuid.UUID) capStream {
	at := capNow.Add(-10 * time.Second)
	return capStream{DataPlane: dp, Form: FormEnforcing, Capabilities: []string{"consumer-service-binding"},
		SentRevision: rev(5), AppliedRevision: rev(5), ReportedAt: &at, ReportedWithID: true,
		OpenedAt: capNow.Add(-time.Hour), SeenAt: capNow.Add(-5 * time.Second), ProgressAt: at,
		InstanceHost: "cp-a", InstanceCaps: []string{CapabilityBindingFilter}, InstanceLive: true}
}

func capIn(rev int64, dps []capDataPlane, streams ...capStream) capInput {
	return capInput{Now: capNow, TTL: 90 * time.Second, Revision: rev, RevisionAt: capNow.Add(-time.Hour),
		DataPlanes: dps, Streams: streams, Required: []string{CapabilityBindingFilter}}
}

func oneDP() (uuid.UUID, []capDataPlane) {
	id := uuid.New()
	return id, []capDataPlane{{ID: id, Name: "edge-1", CertExpiresAt: capNow.Add(24 * time.Hour)}}
}

func streamOf(t *testing.T, in capInput) (string, string) {
	t.Helper()
	v := classifyCapabilities(in)
	if len(v.DataPlanes) != 1 || len(v.DataPlanes[0].Streams) != 1 {
		t.Fatalf("want one data plane with one stream: %+v", v)
	}
	s := v.DataPlanes[0].Streams[0]
	return s.State, s.Reason
}

func TestAStreamIsConfirmedOnlyWhenAppliedSentAndCurrentAgree(t *testing.T) {
	dp, dps := oneDP()
	s := confirmedStream(dp)
	if st, why := streamOf(t, capIn(5, dps, s)); st != StateOK || why != "" {
		t.Fatalf("confirmed: %s %s", st, why)
	}
	v := classifyCapabilities(capIn(5, dps, s))
	if v.State != StateOK || len(v.Reasons) != 0 || v.Scope != ScopeObservedStreams {
		t.Fatalf("environment: %+v", v)
	}
	// A newer revision invalidates the confirmation before it is even sent.
	if st, why := streamOf(t, capIn(6, dps, s)); st != StatePending || why != ReasonAwaitingConfirmation {
		t.Fatalf("newer revision: %s %s", st, why)
	}
	// Applied ahead of what was sent (a cache from elsewhere) confirms nothing.
	ahead := s
	ahead.AppliedRevision = rev(9)
	if st, _ := streamOf(t, capIn(5, dps, ahead)); st == StateOK {
		t.Fatal("a revision never sent on the stream confirmed it")
	}
}

func TestRevisionZeroConfirmsNothing(t *testing.T) {
	dp, dps := oneDP()
	s := confirmedStream(dp)
	s.SentRevision, s.AppliedRevision = rev(0), rev(0)
	if st, why := streamOf(t, capIn(0, dps, s)); st != StatePending || why != ReasonAwaitingConfirmation {
		t.Fatalf("revision 0: %s %s", st, why)
	}
	s.ProgressAt = capNow.Add(-91 * time.Second)
	if st, why := streamOf(t, capIn(0, dps, s)); st != StateUnknown || why != ReasonConfirmationTimeout {
		t.Fatalf("revision 0 after the TTL: %s %s", st, why)
	}
}

func TestACurrentRefusalWinsOverACoincidentServing(t *testing.T) {
	dp, dps := oneDP()
	s := confirmedStream(dp)
	// Sent 6, refused, still serving 5: degraded, whatever else agrees.
	s.SentRevision, s.RefusedRevision = rev(6), 6
	if st, why := streamOf(t, capIn(6, dps, s)); st != StateDegraded || why != ReasonRefused {
		t.Fatalf("refused: %s %s", st, why)
	}
	// Even with serving equal to the revision sent.
	s.AppliedRevision = rev(6)
	if st, why := streamOf(t, capIn(6, dps, s)); st != StateDegraded || why != ReasonRefused {
		t.Fatalf("refused with a coincident serving: %s %s", st, why)
	}
	// The refusal withdrawn on the same revision: recovered.
	s.RefusedRevision = 0
	if st, _ := streamOf(t, capIn(6, dps, s)); st != StateOK {
		t.Fatalf("recovered: %s", st)
	}
	// A refusal older than what is served is not current.
	s.RefusedRevision, s.AppliedRevision = 4, rev(6)
	if st, _ := streamOf(t, capIn(6, dps, s)); st != StateOK {
		t.Fatalf("an older refusal: %s", st)
	}
}

func TestTheFilteredFormIsDegradedWhateverWasApplied(t *testing.T) {
	dp, dps := oneDP()
	s := confirmedStream(dp)
	s.Form, s.Capabilities = FormLegacy, nil
	if st, why := streamOf(t, capIn(5, dps, s)); st != StateDegraded || why != ReasonFilteredForm {
		t.Fatalf("legacy: %s %s", st, why)
	}
}

func TestAReportWithoutIDNeverConfirms(t *testing.T) {
	dp, dps := oneDP()
	s := confirmedStream(dp)
	s.ReportedWithID = false
	if st, why := streamOf(t, capIn(5, dps, s)); st != StateUnknown || why != ReasonUnconfirmableReport {
		t.Fatalf("no id: %s %s", st, why)
	}
}

func TestWaitingIsBoundedDespiteHeartbeatsAndNewSends(t *testing.T) {
	dp, dps := oneDP()
	s := confirmedStream(dp)
	s.AppliedRevision, s.ReportedAt, s.ReportedWithID = nil, nil, false
	s.OpenedAt = capNow.Add(-80 * time.Second)
	s.ProgressAt = s.OpenedAt
	if st, why := streamOf(t, capIn(5, dps, s)); st != StatePending || why != ReasonAwaitingConfirmation {
		t.Fatalf("opened 80 s ago: %s %s", st, why)
	}
	// Heartbeats keep SeenAt fresh, new sends do not move ProgressAt.
	s.ProgressAt = capNow.Add(-91 * time.Second)
	s.SeenAt = capNow
	if st, why := streamOf(t, capIn(5, dps, s)); st != StateUnknown || why != ReasonConfirmationTimeout {
		t.Fatalf("no progress for 91 s: %s %s", st, why)
	}
	// A revision not sent yet waits from its own change, not from before.
	c := confirmedStream(dp)
	in := capIn(6, dps, c)
	in.RevisionAt = capNow.Add(-2 * time.Second)
	c.ProgressAt = capNow.Add(-time.Hour)
	in.Streams = []capStream{c}
	if st, why := streamOf(t, in); st != StatePending || why != ReasonAwaitingConfirmation {
		t.Fatalf("a revision of 2 s ago: %s %s", st, why)
	}
}

func TestAnIncompatibleControlPlaneDegradesItsEnvironmentsOnly(t *testing.T) {
	dp, dps := oneDP()
	s := confirmedStream(dp)
	s.InstanceCaps = nil
	if st, why := streamOf(t, capIn(5, dps, s)); st != StateDegraded || why != ReasonIncompatibleControlPlane {
		t.Fatalf("incompatible: %s %s", st, why)
	}
}

func TestDataPlanesWithoutEvidenceAreUnknown(t *testing.T) {
	dp, dps := oneDP()
	v := classifyCapabilities(capIn(5, dps))
	if v.State != StateUnknown || v.Reasons[ReasonNoLiveStream] != 1 || v.DataPlanes[0].State != StateUnknown {
		t.Fatalf("no stream: %+v", v)
	}
	// An expired certificate not yet revoked never sustains ok.
	dps[0].CertExpiresAt = capNow.Add(-time.Minute)
	v = classifyCapabilities(capIn(5, dps, confirmedStream(dp)))
	if v.State != StateUnknown || v.Reasons[ReasonCertificateExpired] != 1 {
		t.Fatalf("expired certificate: %+v", v)
	}
	// A stream of a control plane that records none.
	dps[0].CertExpiresAt = capNow.Add(time.Hour)
	in := capIn(5, dps, confirmedStream(dp))
	in.Undeclared = map[uuid.UUID]bool{dp: true}
	v = classifyCapabilities(in)
	if v.State != StateUnknown || v.Reasons[ReasonUndeclaredControlPlane] != 1 {
		t.Fatalf("undeclared control plane: %+v", v)
	}
	// Streams past the TTL are not evidence.
	old := confirmedStream(dp)
	old.SeenAt = capNow.Add(-91 * time.Second)
	v = classifyCapabilities(capIn(5, dps, old))
	if v.Reasons[ReasonNoLiveStream] != 1 || len(v.DataPlanes[0].Streams) != 0 {
		t.Fatalf("expired stream counted: %+v", v)
	}
}

func TestAnEnvironmentWithoutDataPlanesIsNone(t *testing.T) {
	v := classifyCapabilities(capIn(5, nil))
	if v.State != StateNone || len(v.Reasons) != 0 || v.DataPlanes == nil {
		t.Fatalf("none: %+v", v)
	}
}

func TestStatesAreRankedAndReasonsKept(t *testing.T) {
	a, b, c, d := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exp := capNow.Add(time.Hour)
	dps := []capDataPlane{{ID: a, Name: "a", CertExpiresAt: exp}, {ID: b, Name: "b", CertExpiresAt: exp},
		{ID: c, Name: "c", CertExpiresAt: exp}, {ID: d, Name: "d", CertExpiresAt: exp}}
	ok := confirmedStream(a)
	pending := confirmedStream(b)
	pending.AppliedRevision = rev(4)
	legacy := confirmedStream(d)
	legacy.Form = FormLegacy
	// c has no stream: unknown.
	v := classifyCapabilities(capIn(5, dps, ok, pending, legacy))
	if v.State != StateDegraded {
		t.Fatalf("degraded first: %s", v.State)
	}
	want := map[string]int{ReasonAwaitingConfirmation: 1, ReasonNoLiveStream: 1, ReasonFilteredForm: 1}
	if !reflect.DeepEqual(v.Reasons, want) {
		t.Fatalf("reasons %v, want %v", v.Reasons, want)
	}
	v = classifyCapabilities(capIn(5, dps[:3], ok, pending))
	if v.State != StateUnknown {
		t.Fatalf("unknown before pending: %s", v.State)
	}
	v = classifyCapabilities(capIn(5, dps[:2], ok, pending))
	if v.State != StatePending {
		t.Fatalf("pending before ok: %s", v.State)
	}
}

func TestSimultaneousStreamsOfOneCertificateAreAllShown(t *testing.T) {
	dp, dps := oneDP()
	one, two := confirmedStream(dp), confirmedStream(dp)
	two.InstanceHost = "cp-b"
	v := classifyCapabilities(capIn(5, dps, one, two))
	p := v.DataPlanes[0]
	if v.State != StateOK || len(p.Streams) != 2 || p.Mixed {
		t.Fatalf("two alike: %+v", p)
	}
	two.AppliedRevision = rev(4)
	v = classifyCapabilities(capIn(5, dps, one, two))
	p = v.DataPlanes[0]
	if !p.Mixed || p.State != StatePending || v.State != StatePending {
		t.Fatalf("diverging: %+v", p)
	}
}

func TestTheViewTellsWhenEachStreamExpires(t *testing.T) {
	dp, dps := oneDP()
	s := confirmedStream(dp)
	v := classifyCapabilities(capIn(5, dps, s))
	got := v.DataPlanes[0].Streams[0]
	if !got.ExpiresAt.Equal(s.SeenAt.Add(90*time.Second)) || got.ControlPlane != "cp-a" ||
		!v.CheckedAt.Equal(capNow) || v.TTLSeconds != 90 {
		t.Fatalf("view: %+v", v)
	}
}

func TestAnUnavailableRegistryIsUnknown(t *testing.T) {
	v := UnavailableCapabilities(capNow)
	if v.State != StateUnknown || v.Reasons[ReasonRegistryUnavailable] != 1 || v.DataPlanes == nil {
		t.Fatalf("unavailable: %+v", v)
	}
}
