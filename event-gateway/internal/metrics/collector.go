// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Package metrics counts each Event API's traffic. The counters only grow:
// Prometheus reads them from the metrics listener, and the flusher writes
// each minute's difference to the console's table.
package metrics

import (
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
)

// Counters are one Event API's metrics in this replica. Every field only
// grows, except the gauges SSEActive and WSActive: the sessions open now.
type Counters struct {
	// ProduceTotal counts the REST produce requests sent to the broker;
	// ProduceErrors, those it refused or did not answer.
	ProduceTotal   atomic.Int64
	ProduceErrors  atomic.Int64
	ProduceLatency Histogram

	ConsumeTotal    atomic.Int64
	ConsumeMessages atomic.Int64

	SSEActive       atomic.Int64
	SSESessions     atomic.Int64
	SSEMessagesSent atomic.Int64

	WSActive      atomic.Int64
	WSSessions    atomic.Int64
	WSMessagesIn  atomic.Int64
	WSMessagesOut atomic.Int64

	// WebhookTotal counts the deliveries started (first attempts); their
	// results are WebhookSuccess and WebhookFailed. WebhookLatency times
	// every attempt.
	WebhookTotal   atomic.Int64
	WebhookSuccess atomic.Int64
	WebhookFailed  atomic.Int64
	WebhookLatency Histogram

	// The broker's failures, in every protocol: publishing (REST produce and
	// WebSocket publish), fetching (REST consume) and subscribing (SSE and
	// WebSocket).
	PublishErrors   atomic.Int64
	FetchErrors     atomic.Int64
	SubscribeErrors atomic.Int64
}

// Collector holds the counters of every Event API this replica served.
type Collector struct {
	mu       sync.RWMutex
	counters map[uuid.UUID]*Counters
}

func NewCollector() *Collector {
	return &Collector{counters: make(map[uuid.UUID]*Counters)}
}

// For returns (or creates) the counters for a given event API.
func (c *Collector) For(eventApiID uuid.UUID) *Counters {
	c.mu.RLock()
	ctr, ok := c.counters[eventApiID]
	c.mu.RUnlock()
	if ok {
		return ctr
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if ctr, ok = c.counters[eventApiID]; ok {
		return ctr
	}
	ctr = &Counters{}
	c.counters[eventApiID] = ctr
	return ctr
}

// each calls fn for every Event API's counters, outside the lock.
func (c *Collector) each(fn func(uuid.UUID, *Counters)) {
	c.mu.RLock()
	ids := make([]uuid.UUID, 0, len(c.counters))
	ctrs := make([]*Counters, 0, len(c.counters))
	for id, ctr := range c.counters {
		ids = append(ids, id)
		ctrs = append(ctrs, ctr)
	}
	c.mu.RUnlock()
	for i, id := range ids {
		fn(id, ctrs[i])
	}
}
