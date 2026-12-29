// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// Promotion status constants
const (
	PromotionPending  = "pending"
	PromotionApproved = "approved"
	PromotionRejected = "rejected"
	PromotionDeployed = "deployed"
	PromotionFailed   = "failed"
	// PromotionRolledBack: the target was given back what it held before
	// the promotion was deployed.
	PromotionRolledBack = "rolled_back"
)

// What the target held before a promotion was deployed there, in
// PromotionRequest.TargetPrevious. Without either (nil), it is not known.
const (
	// TargetPreviousSnapshot: a deployment of the API, which a rollback
	// redeploys.
	TargetPreviousSnapshot = "snapshot"
	// TargetPreviousNone: no deployment of the API. A rollback would remove
	// it from the target, which is the deployment's removal, not a rollback.
	TargetPreviousNone = "none"
)

// PromotionRequest promotes an API (ApiDefinitionID) or an Event API
// (EventApiID) from an environment to another. DefinitionSnapshot is the
// API's definition, or the Event API's EventApiSnapshot.
type PromotionRequest struct {
	ID uuid.UUID `db:"id" json:"id"`
	// uuid.Nil, left out, for an Event API's promotion.
	ApiDefinitionID    uuid.UUID       `db:"api_definition_id" json:"api_definition_id,omitzero"`
	EventApiID         *uuid.UUID      `db:"event_api_id" json:"event_api_id,omitempty"`
	SourceEnvID        uuid.UUID       `db:"source_env_id" json:"source_env_id"`
	TargetEnvID        uuid.UUID       `db:"target_env_id" json:"target_env_id"`
	Status             string          `db:"status" json:"status"`
	DefinitionSnapshot json.RawMessage `db:"definition_snapshot" json:"definition_snapshot"`
	DiffSummary        json.RawMessage `db:"diff_summary" json:"diff_summary,omitempty"`
	RequestedBy        uuid.UUID       `db:"requested_by" json:"requested_by"`
	ReviewedBy         *uuid.UUID      `db:"reviewed_by" json:"reviewed_by,omitempty"`
	ReviewComment      string          `db:"review_comment" json:"review_comment"`
	RequestedAt        time.Time       `db:"requested_at" json:"requested_at"`
	ReviewedAt         *time.Time      `db:"reviewed_at" json:"reviewed_at,omitempty"`
	DeployedAt         *time.Time      `db:"deployed_at" json:"deployed_at,omitempty"`
	TargetPrevious     *string         `db:"target_previous_state" json:"target_previous"`
	// What a rollback restores stays on the server: the target's previous
	// snapshot, and the promotion it was of.
	TargetPreviousSnapshot    json.RawMessage `db:"target_previous_snapshot" json:"-"`
	TargetPreviousPromotionID *uuid.UUID      `db:"target_previous_promotion_id" json:"-"`
	RolledBackBy              *uuid.UUID      `db:"rolled_back_by" json:"rolled_back_by,omitempty"`
	RolledBackAt              *time.Time      `db:"rolled_back_at" json:"rolled_back_at,omitempty"`
}

// CreatePromotionRequest names an API or an Event API.
type CreatePromotionRequest struct {
	ApiDefinitionID uuid.UUID  `json:"api_definition_id"`
	EventApiID      *uuid.UUID `json:"event_api_id"`
	SourceEnvID     uuid.UUID  `json:"source_env_id" binding:"required"`
	TargetEnvID     uuid.UUID  `json:"target_env_id" binding:"required"`
}

type ReviewPromotionRequest struct {
	Action  string `json:"action" binding:"required"` // "approve" or "reject"
	Comment string `json:"comment"`
}

// DiffResult represents the differences between two JSON definitions.
type DiffResult struct {
	Added   []DiffEntry `json:"added,omitempty"`
	Removed []DiffEntry `json:"removed,omitempty"`
	Changed []DiffEntry `json:"changed,omitempty"`
}

type DiffEntry struct {
	Path     string      `json:"path"`
	OldValue interface{} `json:"old_value,omitempty"`
	NewValue interface{} `json:"new_value,omitempty"`
}
