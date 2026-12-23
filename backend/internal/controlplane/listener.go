// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
)

// Listen follows the gateway_config channel on a dedicated connection and
// tells the hub which environment changed, and the data_plane_revoked one to
// end revoked data planes' streams, until ctx ends. After every
// (re)connection, and every `resync` besides, all watched environments are
// reloaded, so a notification missed while disconnected is not a change
// missed. `ready`, if given, is closed once listening the first time.
func Listen(ctx context.Context, dsn string, hub *Hub, resync time.Duration, logger *zap.Logger, ready chan<- struct{}) {
	backoff := time.Second
	for ctx.Err() == nil {
		err := listenOnce(ctx, dsn, hub, resync, &ready)
		if ctx.Err() != nil {
			return
		}
		logger.Warn("config listener disconnected, reconnecting", zap.Error(err), zap.Duration("in", backoff))
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func listenOnce(ctx context.Context, dsn string, hub *Hub, resync time.Duration, ready *chan<- struct{}) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	for _, channel := range []string{repository.ConfigChannel, repository.RevokedChannel} {
		if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
			return err
		}
	}
	if *ready != nil {
		close(*ready)
		*ready = nil
	}
	hub.RefreshAll(ctx)
	for {
		wctx, cancel := context.WithTimeout(ctx, resync)
		n, err := conn.WaitForNotification(wctx)
		cancel()
		switch {
		case err == nil && n.Channel == repository.RevokedChannel:
			hub.Kick([]string{n.Payload})
		case err == nil:
			if env, perr := uuid.Parse(n.Payload); perr == nil {
				_ = hub.Changed(ctx, env)
			}
		case ctx.Err() != nil:
			return nil
		case wctx.Err() != nil: // resync period without notification
			hub.RefreshAll(ctx)
		default:
			return err
		}
	}
}
