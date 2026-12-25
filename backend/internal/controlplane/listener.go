// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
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

// listenerName names the listener's connection in Postgres.
const listenerName = "fuseone-config-listener"

func listenOnce(ctx context.Context, dsn string, hub *Hub, resync time.Duration, ready *chan<- struct{}) error {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return err
	}
	cfg.RuntimeParams["application_name"] = listenerName
	conn, err := pgx.ConnectConfig(ctx, cfg)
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
	// the periodic reload keeps its own deadline: notifications do not
	// postpone it
	next := time.Now().Add(resync)
	for ctx.Err() == nil {
		if !time.Now().Before(next) {
			hub.RefreshAll(ctx)
			next = time.Now().Add(resync)
		}
		wctx, cancel := context.WithDeadline(ctx, next)
		n, err := conn.WaitForNotification(wctx)
		cancel()
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, context.DeadlineExceeded):
			continue // the periodic reload is due
		case err != nil:
			return err // the connection is lost: reconnect
		}
		if n.Channel == repository.RevokedChannel {
			hub.Kick([]string{n.Payload})
		} else if env, perr := uuid.Parse(n.Payload); perr == nil {
			_ = hub.Changed(ctx, env)
		}
	}
	return nil
}
