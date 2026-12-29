// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"encoding/json"
	"reflect"
	"time"

	"github.com/google/uuid"
)

// EventApi represents a managed Event API that exposes a Kafka topic
// through REST, SSE, WebSocket, and Webhook protocols.
type EventApi struct {
	ID                uuid.UUID `json:"id"`
	Name              string    `json:"name"`
	Description       string    `json:"description"`
	Slug              string    `json:"slug"`
	KafkaConnectionID uuid.UUID `json:"kafka_connection_id"`
	TopicName         string    `json:"topic_name"`
	RestProduce       bool      `json:"rest_produce"`
	RestConsume       bool      `json:"rest_consume"`
	SSEEnabled        bool      `json:"sse_enabled"`
	WebsocketEnabled  bool      `json:"websocket_enabled"`
	// WebsocketPublish lets WebSocket sessions publish, under the same
	// rules as REST produce.
	WebsocketPublish bool `json:"websocket_publish"`
	// WebsocketAllowedOrigins are the browser origins, besides the
	// gateway's own, that may open a WebSocket session.
	WebsocketAllowedOrigins []string        `json:"websocket_allowed_origins"`
	WebhookEnabled          bool            `json:"webhook_enabled"`
	ContextPath             string          `json:"context_path"`
	Plugins                 json.RawMessage `json:"plugins"`
	ConsumerGroupPrefix     string          `json:"consumer_group_prefix"`
	AutoOffsetReset         string          `json:"auto_offset_reset"`
	SchemaValidation        bool            `json:"schema_validation"`
	// Status is "active" while the Event API is deployed in an
	// environment, "draft" otherwise.
	Status    string     `json:"status"`
	CreatedBy *uuid.UUID `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	// Deployments are the environments the Event API is deployed in.
	Deployments []EventApiDeployment `json:"deployments"`
}

// Snapshot is what the Event API's routes are built from.
func (ea *EventApi) Snapshot() EventApiSnapshot {
	plugins := ea.Plugins
	if len(plugins) == 0 {
		plugins = json.RawMessage("{}")
	}
	return EventApiSnapshot{
		Slug: ea.Slug, ContextPath: ea.ContextPath, Plugins: plugins,
		RestProduce: ea.RestProduce, RestConsume: ea.RestConsume,
		SSEEnabled: ea.SSEEnabled, WebsocketEnabled: ea.WebsocketEnabled,
	}
}

// EventApiSnapshot holds the settings of an Event API its routes are built
// from: a deployment's, and a promotion's.
type EventApiSnapshot struct {
	Slug             string          `json:"slug"`
	ContextPath      string          `json:"context_path"`
	Plugins          json.RawMessage `json:"plugins"`
	RestProduce      bool            `json:"rest_produce"`
	RestConsume      bool            `json:"rest_consume"`
	SSEEnabled       bool            `json:"sse_enabled"`
	WebsocketEnabled bool            `json:"websocket_enabled"`
}

// EventApiDeployment is an Event API's deployment in an environment.
type EventApiDeployment struct {
	ID            uuid.UUID       `json:"id"`
	EventApiID    uuid.UUID       `json:"event_api_id"`
	EnvironmentID uuid.UUID       `json:"environment_id"`
	RouteIDs      json.RawMessage `json:"route_ids"`
	Snapshot      json.RawMessage `json:"snapshot"`
	DeployedAt    time.Time       `json:"deployed_at"`
	DeployedBy    *uuid.UUID      `json:"deployed_by"`
	// The promotion this deployment is of; nil for a deploy.
	PromotionRequestID *uuid.UUID `json:"promotion_request_id,omitempty"`
	UpdatedAt          time.Time  `json:"updated_at"`
	// Outdated: the routes were built from other settings than the Event
	// API's current ones; deploying again applies them.
	Outdated bool `json:"outdated"`
}

// MarkOutdated sets each deployment's Outdated, comparing its snapshot with
// the Event API's settings as JSON values: the order of the keys does not
// matter. A snapshot that cannot be read is outdated.
func (ea *EventApi) MarkOutdated() {
	current, err := json.Marshal(ea.Snapshot())
	var want any
	if err == nil {
		err = json.Unmarshal(current, &want)
	}
	for i := range ea.Deployments {
		var got any
		ea.Deployments[i].Outdated = err != nil ||
			json.Unmarshal(ea.Deployments[i].Snapshot, &got) != nil || !reflect.DeepEqual(want, got)
	}
}

// EventApiWithConnection enriches an EventApi with the associated KafkaConnection details.
type EventApiWithConnection struct {
	EventApi
	Connection KafkaConnection `json:"connection"`
}

// ValidEventApiStatuses defines the lifecycle statuses for Event APIs.
var ValidEventApiStatuses = map[string]bool{
	"draft":  true,
	"active": true,
}

// ValidAutoOffsetResets defines allowed offset reset strategies.
var ValidAutoOffsetResets = map[string]bool{
	"latest":   true,
	"earliest": true,
}
