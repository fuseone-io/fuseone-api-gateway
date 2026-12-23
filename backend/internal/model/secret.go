// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"time"

	"github.com/google/uuid"
)

type Secret struct {
	ID          uuid.UUID  `db:"id" json:"id"`
	Name        string     `db:"name" json:"name"`
	Description string     `db:"description" json:"description"`
	Tags        []string   `db:"tags" json:"tags"`
	CreatedBy   *uuid.UUID `db:"created_by" json:"created_by,omitempty"`
	CreatedAt   time.Time  `db:"created_at" json:"created_at"`
	UpdatedAt   time.Time  `db:"updated_at" json:"updated_at"`
	// encrypted_value is never exposed in JSON — handled internally
}

type CreateSecretRequest struct {
	Name        string   `json:"name" binding:"required"`
	Description string   `json:"description"`
	Value       string   `json:"value" binding:"required"`
	Tags        []string `json:"tags"`
}

type UpdateSecretRequest struct {
	Description *string   `json:"description"`
	Value       *string   `json:"value"`
	Tags        *[]string `json:"tags"`
}
