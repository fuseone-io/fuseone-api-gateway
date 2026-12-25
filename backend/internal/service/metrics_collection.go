// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"sync"
)

// MetricsCollection runs the internal metrics collection (the scraper and
// its rollup) while the metrics backend is one the gateway-api writes to,
// and stops it while an external Prometheus scrapes the gateway itself: it
// follows switches made in the console, not only the backend at startup.
type MetricsCollection struct {
	parent context.Context
	run    func(ctx context.Context)

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// NewMetricsCollection runs `run` (blocking until its ctx ends) when Set
// says the backend is not external.
func NewMetricsCollection(parent context.Context, run func(ctx context.Context)) *MetricsCollection {
	return &MetricsCollection{parent: parent, run: run}
}

// Set starts the collection for a backend that is not external, or stops it
// for one that is. Each start is a fresh run. A stop waits for the run to
// end: its last batch is written before Set returns.
func (c *MetricsCollection) Set(external bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case !external && c.cancel == nil:
		ctx, cancel := context.WithCancel(c.parent)
		done := make(chan struct{})
		c.cancel, c.done = cancel, done
		go func() {
			defer close(done)
			c.run(ctx)
		}()
	case external && c.cancel != nil:
		c.cancel()
		<-c.done
		c.cancel, c.done = nil, nil
	}
}

// Stop ends the collection.
func (c *MetricsCollection) Stop() { c.Set(true) }
