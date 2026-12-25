// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/repository"
)

// settingsListenerName names the listener's connection in Postgres.
const settingsListenerName = "fuseone-settings-listener"

// FollowSettings follows the settings written, by any instance of the
// API, on a dedicated connection, until ctx ends: a setting of follow
// written is reconciled by its function. After every (re)connection, and
// every `resync` besides, all of them are, so a notification missed
// while disconnected is not a change missed. `ready`, if given, is closed
// once listening the first time.
func FollowSettings(ctx context.Context, dsn string, follow map[string]func(context.Context), resync time.Duration, logger *zap.Logger, ready chan<- struct{}) {
	backoff := time.Second
	for ctx.Err() == nil {
		err := followOnce(ctx, dsn, follow, resync, &ready)
		if ctx.Err() != nil {
			return
		}
		logger.Warn("settings listener disconnected, reconnecting", zap.Error(err), zap.Duration("in", backoff))
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func followOnce(ctx context.Context, dsn string, follow map[string]func(context.Context), resync time.Duration, ready *chan<- struct{}) error {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return err
	}
	cfg.RuntimeParams["application_name"] = settingsListenerName
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN "+repository.SettingsChannel); err != nil {
		return err
	}
	if *ready != nil {
		close(*ready)
		*ready = nil
	}
	all := func() {
		for _, reconcile := range follow {
			reconcile(ctx)
		}
	}
	all()
	for {
		wctx, cancel := context.WithTimeout(ctx, resync)
		n, err := conn.WaitForNotification(wctx)
		cancel()
		switch {
		case err == nil:
			if reconcile, ok := follow[n.Payload]; ok {
				reconcile(ctx)
			}
		case ctx.Err() != nil:
			return nil
		case wctx.Err() != nil: // resync period without notification
			all()
		default:
			return err
		}
	}
}
