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
// webhook workers to match. An Event API that becomes routable (it comes
// back with its connection, or its provider opens at last) may have missed
// schema changes: its schema is loaded again before it takes traffic. The
// others keep theirs.
func (w configWatch) refresh(ctx context.Context) error {
	if err := w.configs.Refresh(ctx, w.schemas.Reload); err != nil {
		w.logger.Error("reload event api configs", zap.Error(err))
		return err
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
