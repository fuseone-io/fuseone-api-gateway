// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"time"

	"go.uber.org/zap"
)

const (
	purgeBatch    = 1000
	purgeInterval = time.Hour
)

// purger deletes finished deliveries.
type purger interface {
	PurgeCompleted(ctx context.Context, before time.Time, limit int) (int64, error)
}

// RunJanitor deletes the deliveries that finished more than retention ago,
// now and every hour, until ctx ends. Every replica runs it; the deletes
// do not conflict.
func RunJanitor(ctx context.Context, p purger, retention time.Duration, logger *zap.Logger) {
	runJanitor(ctx, p, retention, purgeInterval, logger)
}

func runJanitor(ctx context.Context, p purger, retention, every time.Duration, logger *zap.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		purgeOnce(ctx, p, retention, logger)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// purgeOnce deletes in batches, so no statement holds many rows.
func purgeOnce(ctx context.Context, p purger, retention time.Duration, logger *zap.Logger) {
	before := time.Now().Add(-retention)
	var total int64
	for ctx.Err() == nil {
		n, err := p.PurgeCompleted(ctx, before, purgeBatch)
		if err != nil {
			if ctx.Err() == nil {
				logger.Warn("purge webhook deliveries", zap.Error(err))
			}
			return
		}
		total += n
		if n < purgeBatch {
			break
		}
	}
	if total > 0 {
		logger.Info("purged webhook deliveries", zap.Int64("deliveries", total))
	}
}
