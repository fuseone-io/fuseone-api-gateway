// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/event-gateway/internal/repository"
	"github.com/fuseone/event-gateway/internal/schema"
	"github.com/fuseone/event-gateway/internal/service"
	"github.com/fuseone/event-gateway/internal/webhook"
)

// configWatch keeps the Event APIs, their providers, the webhook workers
// and the schemas in step with the database.
type configWatch struct {
	listener *repository.PGListener
	configs  *service.ConfigManager
	webhooks *webhook.Engine
	schemas  *schema.Validator
	logger   *zap.Logger
}

// refresh reloads the Event APIs and their connections, then moves the
// webhook workers to match. An Event API that comes back, with its
// connection, missed the schema changes made while it was away: its schema
// is loaded again. The others keep theirs.
func (w configWatch) refresh(ctx context.Context) error {
	before := make(map[uuid.UUID]bool)
	for _, api := range w.configs.ListAll() {
		before[api.ID] = true
	}
	if err := w.configs.LoadAll(ctx); err != nil {
		w.logger.Error("reload event api configs", zap.Error(err))
		return err
	}
	for _, api := range w.configs.ListAll() {
		if !before[api.ID] {
			w.schemas.Reload(ctx, api.ID, api.SchemaValidation)
		}
	}
	w.webhooks.OnConfigChanged(ctx)
	return nil
}

// run follows, until ctx ends, the changes to Event APIs and to
// connections, reloading after each (re)subscription as notifications sent
// while the listener was away are lost, and retries the Event APIs whose
// connection did not open.
func (w configWatch) run(ctx context.Context) {
	go w.listener.ListenAndResync(ctx, "event_api_config_changed", func() {
		if w.refresh(ctx) == nil {
			w.schemas.LoadAll(ctx, w.configs.ListAll())
		}
	}, func(payload string) {
		_ = w.refresh(ctx)
		if id, err := uuid.Parse(payload); err == nil {
			if api, ok := w.configs.GetByID(id); ok {
				w.schemas.Reload(ctx, id, api.SchemaValidation)
			}
		}
	})
	reload := func() { _ = w.refresh(ctx) }
	go w.listener.ListenAndResync(ctx, "kafka_connection_changed", reload, func(string) { reload() })
	go w.configs.RetryUnavailable(ctx, func(ctx context.Context) { _ = w.refresh(ctx) })
}
