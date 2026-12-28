// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"time"

	"github.com/google/uuid"
)

// EventApiPermission is a consumer's access rule on an Event API. The
// table's rate_limit and rate_window_sec columns are no longer used.
type EventApiPermission struct {
	ID           uuid.UUID `json:"id"`
	EventApiID   uuid.UUID `json:"event_api_id"`
	ConsumerName string    `json:"consumer_name"`
	CanProduce   bool      `json:"can_produce"`
	CanConsume   bool      `json:"can_consume"`
	CanStream    bool      `json:"can_stream"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}
