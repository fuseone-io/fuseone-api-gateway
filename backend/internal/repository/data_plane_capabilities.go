// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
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
func UnavailableCapabilities(time.Time) *CapabilityView { return &CapabilityView{} }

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
	InstanceHost    string
	InstanceCaps    []string
	// The instance's own presence: stopped, or past the TTL, is not live.
	InstanceLive bool
}

func classifyCapabilities(capInput) CapabilityView { return CapabilityView{} }
