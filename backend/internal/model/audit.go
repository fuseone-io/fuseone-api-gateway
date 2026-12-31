// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"time"

	"github.com/google/uuid"
)

type AuditLog struct {
	ID           uuid.UUID `db:"id" json:"id"`
	UserID       uuid.UUID `db:"user_id" json:"user_id"`
	UserName     string    `db:"user_name" json:"user_name"`
	Action       string    `db:"action" json:"action"`
	ResourceType string    `db:"resource_type" json:"resource_type"`
	ResourceID   *string   `db:"resource_id" json:"resource_id,omitempty"`
	Details      string    `db:"details" json:"details"`
	IPAddress    string    `db:"ip_address" json:"ip_address"`
	UserAgent    string    `db:"user_agent" json:"user_agent"`
	Status       string    `db:"status" json:"status"`
	ErrorMessage string    `db:"error_message" json:"error_message,omitempty"`
	// The API token the action came with, as it was named then.
	APITokenID   *uuid.UUID `db:"api_token_id" json:"api_token_id,omitempty"`
	APITokenName string     `db:"api_token_name" json:"api_token_name,omitempty"`
	CreatedAt    time.Time  `db:"created_at" json:"created_at"`

	// ActorKind is who acted: a person, or an automation (service).
	ActorKind string `db:"actor_kind" json:"actor_kind"`
}

type AuditListResponse struct {
	Logs       []AuditLog `json:"logs"`
	TotalCount int        `json:"total_count"`
	Page       int        `json:"page"`
	PageSize   int        `json:"page_size"`
}
