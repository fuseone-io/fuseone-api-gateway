// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"context"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Sample is one Event API's row of a minute in the console's table: what
// one replica counted in that minute, and the sessions it had open at its
// end.
type Sample struct {
	EventApiID       uuid.UUID
	ProduceTotal     int64
	ProduceErrors    int64
	ProduceLatencyUs int64 // the produce requests' total, in microseconds
	ConsumeTotal     int64
	ConsumeMessages  int64
	SSEConnections   int64 // gauge
	SSEMessages      int64
	WSConnections    int64 // gauge
	WSMessagesIn     int64
	WSMessagesOut    int64
	WebhookTotal     int64
	WebhookSuccess   int64
	WebhookFailed    int64
}

// Store keeps the samples: the backend's event_gateway_metrics.
type Store interface {
	// WriteSamples adds a minute's samples of one replica, all or none.
	WriteSamples(ctx context.Context, ts time.Time, instance string, samples []Sample) error
	// PurgeSamples deletes up to limit samples older than before.
	PurgeSamples(ctx context.Context, before time.Time, limit int) (int64, error)
}

const (
	purgeBatch    = 5000
	purgeInterval = time.Hour
	flushTimeout  = 10 * time.Second
)

// Flusher writes every minute what this replica counted, so the console
// sums every replica's rows. It remembers what it wrote: the counters are
// never reset, and a failed write is carried by the next one.
type Flusher struct {
	collector *Collector
	store     Store
	instance  string
	logger    *zap.Logger
	// written is the cumulative value of each Event API's counters at the
	// last write that succeeded.
	written map[uuid.UUID]Sample
	failing bool
}

// NewFlusher names this replica's rows instance (the pod's name).
func NewFlusher(c *Collector, store Store, instance string, logger *zap.Logger) *Flusher {
	return &Flusher{
		collector: c,
		store:     store,
		instance:  instance,
		logger:    logger,
		written:   make(map[uuid.UUID]Sample),
	}
}

// cumulative reads an Event API's counters as a sample.
func cumulative(id uuid.UUID, c *Counters) Sample {
	return Sample{
		EventApiID:       id,
		ProduceTotal:     c.ProduceTotal.Load(),
		ProduceErrors:    c.ProduceErrors.Load(),
		ProduceLatencyUs: c.ProduceLatency.snapshot().sum.Microseconds(),
		ConsumeTotal:     c.ConsumeTotal.Load(),
		ConsumeMessages:  c.ConsumeMessages.Load(),
		SSEConnections:   c.SSEActive.Load(),
		SSEMessages:      c.SSEMessagesSent.Load(),
		WSConnections:    c.WSActive.Load(),
		WSMessagesIn:     c.WSMessagesIn.Load(),
		WSMessagesOut:    c.WSMessagesOut.Load(),
		WebhookTotal:     c.WebhookTotal.Load(),
		WebhookSuccess:   c.WebhookSuccess.Load(),
		WebhookFailed:    c.WebhookFailed.Load(),
	}
}

// since is what grew from prev to s; the gauges keep their value.
func (s Sample) since(prev Sample) Sample {
	return Sample{
		EventApiID:       s.EventApiID,
		ProduceTotal:     s.ProduceTotal - prev.ProduceTotal,
		ProduceErrors:    s.ProduceErrors - prev.ProduceErrors,
		ProduceLatencyUs: s.ProduceLatencyUs - prev.ProduceLatencyUs,
		ConsumeTotal:     s.ConsumeTotal - prev.ConsumeTotal,
		ConsumeMessages:  s.ConsumeMessages - prev.ConsumeMessages,
		SSEConnections:   s.SSEConnections,
		SSEMessages:      s.SSEMessages - prev.SSEMessages,
		WSConnections:    s.WSConnections,
		WSMessagesIn:     s.WSMessagesIn - prev.WSMessagesIn,
		WSMessagesOut:    s.WSMessagesOut - prev.WSMessagesOut,
		WebhookTotal:     s.WebhookTotal - prev.WebhookTotal,
		WebhookSuccess:   s.WebhookSuccess - prev.WebhookSuccess,
		WebhookFailed:    s.WebhookFailed - prev.WebhookFailed,
	}
}

func (s Sample) empty() bool {
	s.EventApiID = uuid.Nil
	return s == Sample{}
}

// Flush writes, under ts, what each Event API counted since the last write.
// Only Run, or the caller once Run returned, calls it.
func (f *Flusher) Flush(ctx context.Context, ts time.Time) error {
	var now []Sample
	var deltas []Sample
	f.collector.each(func(id uuid.UUID, c *Counters) {
		cur := cumulative(id, c)
		now = append(now, cur)
		if d := cur.since(f.written[id]); !d.empty() {
			deltas = append(deltas, d)
		}
	})
	if len(deltas) > 0 {
		if err := f.store.WriteSamples(ctx, ts, f.instance, deltas); err != nil {
			return err
		}
	}
	for _, s := range now {
		f.written[s.EventApiID] = s
	}
	return nil
}

// nextMinute is the minute boundary after t.
func nextMinute(t time.Time) time.Time {
	return t.Truncate(time.Minute).Add(time.Minute)
}

// flushMinuteEnding writes the minute that ends at boundary, labelled with
// its start.
func (f *Flusher) flushMinuteEnding(ctx context.Context, boundary time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, flushTimeout)
	defer cancel()
	return f.Flush(ctx, boundary.Add(-time.Minute))
}

// Run writes each minute when it ends, and deletes the samples older than
// retention now and every hour, until ctx ends. Every replica runs it; the
// deletes do not conflict. Call Final after it returns.
func (f *Flusher) Run(ctx context.Context, retention time.Duration) {
	f.purge(ctx, time.Now(), retention)
	lastPurge := time.Now()
	for {
		boundary := nextMinute(time.Now())
		t := time.NewTimer(time.Until(boundary))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		f.report(f.flushMinuteEnding(ctx, boundary))
		if time.Since(lastPurge) >= purgeInterval {
			f.purge(ctx, time.Now(), retention)
			lastPurge = time.Now()
		}
	}
}

// Final writes what the minute under way counted so far, on shutdown, once
// the server stopped taking requests and Run returned.
func (f *Flusher) Final(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, flushTimeout)
	defer cancel()
	if err := f.Flush(ctx, time.Now().UTC().Truncate(time.Minute)); err != nil {
		f.logger.Warn("writing the last minute's metrics", zap.Error(err))
	}
}

// report logs a write that fails once, until one succeeds again.
func (f *Flusher) report(err error) {
	switch {
	case err != nil && !f.failing:
		f.failing = true
		f.logger.Warn("writing metrics failed: the next minutes carry them", zap.Error(err))
	case err == nil && f.failing:
		f.failing = false
		f.logger.Info("writing metrics again")
	}
}

// purge deletes in batches, so no statement holds many rows.
func (f *Flusher) purge(ctx context.Context, now time.Time, retention time.Duration) {
	before := now.Add(-retention)
	var total int64
	for ctx.Err() == nil {
		n, err := f.store.PurgeSamples(ctx, before, purgeBatch)
		if err != nil {
			if ctx.Err() == nil {
				f.logger.Warn("purge metrics", zap.Error(err))
			}
			return
		}
		total += n
		if n < purgeBatch {
			break
		}
	}
	if total > 0 {
		f.logger.Info("purged metrics", zap.Int64("samples", total), zap.Time("before", before))
	}
}
