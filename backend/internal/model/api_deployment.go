// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type ApiDeployment struct {
	ID                 uuid.UUID       `db:"id" json:"id"`
	ApiDefinitionID    uuid.UUID       `db:"api_definition_id" json:"api_definition_id"`
	EnvironmentID      uuid.UUID       `db:"environment_id" json:"environment_id"`
	ServiceID          *string         `db:"service_id" json:"service_id,omitempty"`
	RouteIDs           json.RawMessage `db:"route_ids" json:"route_ids"`
	SyncStatus         string          `db:"sync_status" json:"sync_status"`
	DeployedAt         *time.Time      `db:"deployed_at" json:"deployed_at,omitempty"`
	DeployedBy         *uuid.UUID      `db:"deployed_by" json:"deployed_by,omitempty"`
	DefinitionSnapshot json.RawMessage `db:"definition_snapshot" json:"definition_snapshot,omitempty"`
	// The promotion this deployment is of; nil for a deploy of the API.
	PromotionRequestID *uuid.UUID `db:"promotion_request_id" json:"promotion_request_id,omitempty"`
	CreatedAt          time.Time  `db:"created_at" json:"created_at"`
	UpdatedAt          time.Time  `db:"updated_at" json:"updated_at"`
}
