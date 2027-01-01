// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// Application is who consumes an API through plans. Its owner is a person
// or a service account; OwnerKind is read from the owner.
type Application struct {
	ID          uuid.UUID  `json:"id"`
	Slug        string     `json:"slug"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	OwnerID     *uuid.UUID `json:"owner_id"`
	OwnerKind   string     `json:"owner_kind,omitempty"`
	Status      string     `json:"status"`
	Version     int64      `json:"version"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	ArchivedAt  *time.Time `json:"archived_at,omitempty"`
}

// Plan is a plan of an API: its offer (current state) and the draft of its
// technical rules. LatestRevision is the latest frozen revision of them.
type Plan struct {
	ID              uuid.UUID       `json:"id"`
	APIDefinitionID uuid.UUID       `json:"api_definition_id"`
	Slug            string          `json:"slug"`
	Security        string          `json:"security"`
	Status          string          `json:"status"`
	Validation      string          `json:"validation"`
	Name            string          `json:"name"`
	Description     string          `json:"description"`
	Characteristics []string        `json:"characteristics"`
	Position        int             `json:"position"`
	Draft           json.RawMessage `json:"draft"`
	LatestRevision  *int            `json:"latest_revision"`
	Version         int64           `json:"version"`
	OfferVersion    int64           `json:"offer_version"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
	ClosedAt        *time.Time      `json:"closed_at,omitempty"`
	// Deployments are the environments whose deployment serves the plan,
	// with the revision each serves. Filled by the plan endpoints only.
	Deployments *[]PlanDeployment `json:"deployments,omitempty"`
}

// PlanDeployment is the revision of a plan one environment serves.
type PlanDeployment struct {
	EnvironmentID uuid.UUID `json:"environment_id"`
	Revision      int       `json:"revision"`
}

// PlanRevision is a frozen, immutable copy of a plan's technical rules.
type PlanRevision struct {
	PlanID    uuid.UUID       `json:"plan_id"`
	Revision  int             `json:"revision"`
	Security  string          `json:"security"`
	Body      json.RawMessage `json:"body"`
	BodyHash  string          `json:"body_hash"`
	CreatedAt time.Time       `json:"created_at"`
}

// APIPlanSettings are an API's settings for plans, fixed by each deployment.
type APIPlanSettings struct {
	APIDefinitionID       uuid.UUID       `json:"api_definition_id"`
	KeyHeader             string          `json:"key_header"`
	UpstreamAuthorization string          `json:"upstream_authorization"`
	Filter                json.RawMessage `json:"filter"`
	Version               int64           `json:"version"`
}

// PlanSubscription is an application on a plan of an API, in one environment.
type PlanSubscription struct {
	ID              uuid.UUID  `json:"id"`
	APIDefinitionID uuid.UUID  `json:"api_definition_id"`
	PlanID          uuid.UUID  `json:"plan_id"`
	ApplicationID   uuid.UUID  `json:"application_id"`
	EnvironmentID   uuid.UUID  `json:"environment_id"`
	Status          string     `json:"status"`
	StartsAt        *time.Time `json:"starts_at"`
	EndsAt          *time.Time `json:"ends_at"`
	RequestComment  string     `json:"request_comment"`
	DecidedAt       *time.Time `json:"decided_at,omitempty"`
	ClosedAt        *time.Time `json:"closed_at,omitempty"`
	CloseReason     *string    `json:"close_reason,omitempty"`
	Version         int64      `json:"version"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// PlanKey is what can be read of a key: never its verifier, never the token.
type PlanKey struct {
	ID             uuid.UUID  `json:"id"`
	SubscriptionID uuid.UUID  `json:"subscription_id"`
	Hint           string     `json:"hint"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      *time.Time `json:"expires_at"`
	GraceUntil     *time.Time `json:"grace_until"`
	ReplacedBy     *uuid.UUID `json:"replaced_by"`
	RevokedAt      *time.Time `json:"revoked_at"`
	RevokedReason  *string    `json:"revoked_reason"`
}

// Plan security types of P1.
const (
	PlanSecurityKeyless = "keyless"
	PlanSecurityAPIKey  = "api_key"
)

// Plan statuses.
const (
	PlanStaging    = "staging"
	PlanPublished  = "published"
	PlanDeprecated = "deprecated"
	PlanClosed     = "closed"
)

// Subscription statuses.
const (
	PlanSubscriptionPending  = "pending"
	PlanSubscriptionAccepted = "accepted"
	PlanSubscriptionPaused   = "paused"
	PlanSubscriptionRejected = "rejected"
	PlanSubscriptionClosed   = "closed"
)

// How a deployment authenticates its calls: with consumers and consumer
// groups (legacy) or with the plans of its API.
const (
	AuthModeLegacy = "legacy"
	AuthModePlans  = "plans"
)
