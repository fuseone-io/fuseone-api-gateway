// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// CapabilityBindingFilter is what a control plane instance records of
// itself when it filters what each stream gets by the capabilities the
// data plane announces (its image says the same in a label).
const CapabilityBindingFilter = "consumer-service-binding-filter"

// The states of a stream, a data plane and an environment, best first.
const (
	StateOK = "ok"
	// Waiting for a confirmation, within the TTL.
	StatePending = "pending"
	// No evidence that holds: none, gone past the TTL, or not enough.
	StateUnknown = "unknown"
	// Evidence of a configuration without the bound consumers, of a
	// refused revision or of a control plane that does not filter.
	StateDegraded = "degraded"
	// An environment without any data plane registered.
	StateNone = "none"
)

// Why a stream, a data plane or an environment is not ok.
const (
	ReasonAwaitingConfirmation     = "awaiting_confirmation"
	ReasonConfirmationTimeout      = "confirmation_timeout"
	ReasonUnconfirmableReport      = "unconfirmable_report"
	ReasonNoLiveStream             = "no_live_stream"
	ReasonUndeclaredControlPlane   = "undeclared_control_plane"
	ReasonCertificateExpired       = "certificate_expired"
	ReasonRegistryUnavailable      = "registry_unavailable"
	ReasonFilteredForm             = "filtered_form"
	ReasonRefused                  = "refused"
	ReasonIncompatibleControlPlane = "incompatible_control_plane"
	ReasonCacheUnsafe              = "cache_unsafe"
)

// ScopeObservedStreams: ok speaks of the streams the registry sees. A
// control plane that records none (an earlier version) can serve a data
// plane out of sight; check the replicas before taking ok for the fleet.
const ScopeObservedStreams = "observed_streams"

// CapabilityView is what the console shows of an environment's data planes.
type CapabilityView struct {
	Revision   int64                   `json:"revision"`
	State      string                  `json:"state"`
	Scope      string                  `json:"scope"`
	Reasons    map[string]int          `json:"reasons"`
	CheckedAt  time.Time               `json:"checked_at"`
	TTLSeconds int                     `json:"ttl_seconds"`
	DataPlanes []DataPlaneCapabilities `json:"data_planes"`
}

// DataPlaneCapabilities is one registered, unrevoked data plane: Mixed
// when its live streams (one certificate, several connections) diverge.
type DataPlaneCapabilities struct {
	Name    string       `json:"name"`
	State   string       `json:"state"`
	Reasons []string     `json:"reasons"`
	Mixed   bool         `json:"mixed"`
	Streams []StreamView `json:"streams"`
}

// StreamView is a live stream of a data plane.
type StreamView struct {
	State           string    `json:"state"`
	Reason          string    `json:"reason,omitempty"`
	Form            string    `json:"form"`
	Capabilities    []string  `json:"capabilities"`
	SentRevision    *int64    `json:"sent_revision"`
	AppliedRevision *int64    `json:"applied_revision"`
	RefusedRevision int64     `json:"refused_revision"`
	Version         string    `json:"version"`
	ControlPlane    string    `json:"control_plane"`
	OpenedAt        time.Time `json:"opened_at"`
	SeenAt          time.Time `json:"seen_at"`
	ExpiresAt       time.Time `json:"expires_at"`
}

// UnavailableCapabilities is the view when the registry cannot be read.
func UnavailableCapabilities(now time.Time) *CapabilityView {
	return &CapabilityView{State: StateUnknown, Scope: ScopeObservedStreams,
		Reasons: map[string]int{ReasonRegistryUnavailable: 1}, CheckedAt: now, DataPlanes: []DataPlaneCapabilities{}}
}

// capInput is what the registry holds of an environment at one instant.
type capInput struct {
	Now time.Time
	TTL time.Duration
	// The environment's revision, and when it took it.
	Revision   int64
	RevisionAt time.Time
	DataPlanes []capDataPlane
	// Open streams of the environment, with their instances.
	Streams []capStream
	// Data planes whose current stream no instance recorded.
	Undeclared map[uuid.UUID]bool
	// What an instance must record of itself.
	Required []string
}

type capDataPlane struct {
	ID            uuid.UUID
	Name          string
	CertExpiresAt time.Time
}

type capStream struct {
	DataPlane       uuid.UUID
	Form            string
	Capabilities    []string
	Version         string
	SentRevision    *int64
	AppliedRevision *int64
	RefusedRevision int64
	ReportedAt      *time.Time
	ReportedWithID  bool
	OpenedAt        time.Time
	SeenAt          time.Time
	ProgressAt      time.Time
	InstanceSeenAt  time.Time
	InstanceHost    string
	InstanceCaps    []string
	// The instance's own presence: stopped, or past the TTL, is not live.
	InstanceLive bool
	// Its gateway reported an earlier configuration left in its cache.
	CacheUnsafe bool
}

// cacheUnsafe tells whether a report's errors say that an earlier
// configuration remains in the gateway's cache.
func cacheUnsafe(errors []string) bool {
	return slices.ContainsFunc(errors, func(e string) bool { return strings.HasPrefix(e, CacheErrorPrefix) })
}

var stateRank = map[string]int{StateOK: 0, StatePending: 1, StateUnknown: 2, StateDegraded: 3}

func reasonState(reason string) string {
	switch reason {
	case ReasonFilteredForm, ReasonRefused, ReasonIncompatibleControlPlane, ReasonCacheUnsafe:
		return StateDegraded
	case ReasonAwaitingConfirmation:
		return StatePending
	}
	return StateUnknown
}

func eq(p *int64, v int64) bool { return p != nil && *p == v }

// streamState: degraded evidence first, then what cannot confirm, then
// the confirmation itself, then the wait, bounded by the TTL.
func (in capInput) streamState(s capStream) (string, string) {
	if s.Form != FormEnforcing {
		return StateDegraded, ReasonFilteredForm
	}
	// A refusal is current unless a later revision was served since.
	if s.RefusedRevision > 0 && (s.AppliedRevision == nil || s.RefusedRevision >= *s.AppliedRevision) {
		return StateDegraded, ReasonRefused
	}
	// What it confirmed does not hold: a start without the control
	// plane could serve an earlier configuration.
	if s.CacheUnsafe {
		return StateDegraded, ReasonCacheUnsafe
	}
	for _, c := range in.Required {
		if !slices.Contains(s.InstanceCaps, c) {
			return StateDegraded, ReasonIncompatibleControlPlane
		}
	}
	if s.ReportedAt != nil && !s.ReportedWithID {
		return StateUnknown, ReasonUnconfirmableReport
	}
	since := s.ProgressAt
	if s.ReportedWithID && s.SentRevision != nil && *s.SentRevision > 0 && eq(s.AppliedRevision, *s.SentRevision) {
		if *s.SentRevision == in.Revision {
			return StateOK, ""
		}
		// Only a confirmed stream starts a fresh wait when the
		// environment changes before the next send.
		if in.RevisionAt.After(since) {
			since = in.RevisionAt
		}
	}
	if in.Now.Sub(since) > in.TTL {
		return StateUnknown, ReasonConfirmationTimeout
	}
	return StatePending, ReasonAwaitingConfirmation
}

func (in capInput) live(s capStream) bool {
	return s.InstanceLive && !s.SeenAt.Before(in.Now.Add(-in.TTL))
}

func classifyCapabilities(in capInput) CapabilityView {
	v := CapabilityView{Revision: in.Revision, Scope: ScopeObservedStreams, Reasons: map[string]int{},
		CheckedAt: in.Now, TTLSeconds: int(in.TTL / time.Second), DataPlanes: []DataPlaneCapabilities{}}
	if len(in.DataPlanes) == 0 {
		v.State = StateNone
		return v
	}
	byDP := map[uuid.UUID][]capStream{}
	for _, s := range in.Streams {
		if in.live(s) {
			byDP[s.DataPlane] = append(byDP[s.DataPlane], s)
		}
	}
	v.State = StateOK
	for _, d := range in.DataPlanes {
		p := DataPlaneCapabilities{Name: d.Name, State: StateOK, Reasons: []string{}, Streams: []StreamView{}}
		add := func(reason string) {
			if !slices.Contains(p.Reasons, reason) {
				p.Reasons = append(p.Reasons, reason)
			}
		}
		streams := byDP[d.ID]
		if len(streams) == 0 {
			add(ReasonNoLiveStream)
		}
		if !d.CertExpiresAt.After(in.Now) {
			add(ReasonCertificateExpired)
		}
		if in.Undeclared[d.ID] {
			add(ReasonUndeclaredControlPlane)
		}
		var signature string
		for i, s := range streams {
			state, reason := in.streamState(s)
			if reason != "" {
				add(reason)
			}
			last := s.SeenAt
			if !s.InstanceSeenAt.IsZero() && s.InstanceSeenAt.Before(last) {
				last = s.InstanceSeenAt
			}
			p.Streams = append(p.Streams, StreamView{State: state, Reason: reason, Form: s.Form,
				Capabilities: nonNil(s.Capabilities), SentRevision: s.SentRevision, AppliedRevision: s.AppliedRevision,
				RefusedRevision: s.RefusedRevision, Version: s.Version, ControlPlane: s.InstanceHost,
				OpenedAt: s.OpenedAt, SeenAt: s.SeenAt, ExpiresAt: last.Add(in.TTL)})
			applied := "-"
			if s.AppliedRevision != nil {
				applied = strconv.FormatInt(*s.AppliedRevision, 10)
			}
			sig := strings.Join([]string{s.Form, strings.Join(s.Capabilities, " "), applied, state}, "|")
			if i == 0 {
				signature = sig
			} else if sig != signature {
				p.Mixed = true
			}
		}
		for _, r := range p.Reasons {
			if st := reasonState(r); stateRank[st] > stateRank[p.State] {
				p.State = st
			}
			v.Reasons[r]++
		}
		if stateRank[p.State] > stateRank[v.State] {
			v.State = p.State
		}
		v.DataPlanes = append(v.DataPlanes, p)
	}
	return v
}
