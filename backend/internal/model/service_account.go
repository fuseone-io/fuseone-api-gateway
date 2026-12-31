// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"time"

	"github.com/google/uuid"
)

// The kinds of account: a person signs in; a service account is an
// automation's identity, which acts only with its tokens.
const (
	UserKindPerson  = "person"
	UserKindService = "service"
)

// The states of a service account: active, suspended (reversible) or
// retired (final).
const (
	ServiceAccountActive    = "active"
	ServiceAccountSuspended = "suspended"
	ServiceAccountRetired   = "retired"
)

// ServiceAccount is an automation's identity: no password, email or second
// factor; its permissions come from its role, as a person's do.
type ServiceAccount struct {
	ID          uuid.UUID  `json:"id"`
	Username    string     `json:"username"`
	DisplayName string     `json:"display_name"`
	Description string     `json:"description"`
	RoleID      uuid.UUID  `json:"role_id"`
	RoleName    string     `json:"role_name"`
	Status      string     `json:"status"`
	CreatedBy   *uuid.UUID `json:"created_by,omitempty"`
	RetiredAt   *time.Time `json:"retired_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`

	// RolePermissions are what its role grants now.
	RolePermissions []string `json:"role_permissions"`
	// CreatedByUsername names the person in CreatedBy, while they exist.
	CreatedByUsername *string `json:"created_by_username,omitempty"`
}

// AssignableRole is a role the caller may give a service account now.
type AssignableRole struct {
	ID          uuid.UUID `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Permissions []string  `json:"permissions"`
}

// CreateServiceAccountRequest is a new service account; it starts active.
type CreateServiceAccountRequest struct {
	Username    string    `json:"username"`
	DisplayName string    `json:"display_name"`
	Description string    `json:"description"`
	RoleID      uuid.UUID `json:"role_id"`
}

// UpdateServiceAccountRequest changes what is sent; Status is active or
// suspended.
type UpdateServiceAccountRequest struct {
	DisplayName *string    `json:"display_name"`
	Description *string    `json:"description"`
	RoleID      *uuid.UUID `json:"role_id"`
	Status      *string    `json:"status"`
}
