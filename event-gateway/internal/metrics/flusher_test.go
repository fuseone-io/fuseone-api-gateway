// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

type written struct {
	ts       time.Time
	instance string
	samples  []Sample
}

type fakeStore struct {
	mu      sync.Mutex
	fail    error
	writes  []written
	purged  []time.Time
	pending int64 // rows PurgeSamples reports before running dry
}

func (s *fakeStore) WriteSamples(_ context.Context, ts time.Time, instance string, samples []Sample) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	s.writes = append(s.writes, written{ts, instance, append([]Sample(nil), samples...)})
	return nil
}

func (s *fakeStore) PurgeSamples(_ context.Context, before time.Time, limit int) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purged = append(s.purged, before)
	n := min(s.pending, int64(limit))
	s.pending -= n
	return n, nil
}

func (s *fakeStore) last(t *testing.T) written {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.writes) == 0 {
		t.Fatal("nothing written")
	}
	return s.writes[len(s.writes)-1]
}

func sampleOf(t *testing.T, w written, id uuid.UUID) Sample {
	t.Helper()
	for _, s := range w.samples {
		if s.EventApiID == id {
			return s
		}
	}
	t.Fatalf("no sample for %s in %+v", id, w.samples)
	return Sample{}
}

var minute = time.Date(2026, 12, 28, 10, 15, 0, 0, time.UTC)

// Each flush writes what happened since the last one written: the
// counters are never reset, the flusher keeps what it wrote.
func TestFlushWritesDeltas(t *testing.T) {
	c := NewCollector()
	store := &fakeStore{}
	f := NewFlusher(c, store, "eg-0", zap.NewNop())
	id := uuid.New()
	ctr := c.For(id)
	ctr.ProduceTotal.Add(5)
	ctr.ProduceErrors.Add(1)
	ctr.ProduceLatency.Observe(2 * time.Millisecond)
	ctr.ProduceLatency.Observe(4 * time.Millisecond)
	ctr.ConsumeTotal.Add(2)
	ctr.ConsumeMessages.Add(9)
	ctr.SSEActive.Add(3)
	ctr.SSEMessagesSent.Add(4)
	ctr.WSActive.Add(1)
	ctr.WSMessagesIn.Add(2)
	ctr.WSMessagesOut.Add(3)
	ctr.WebhookTotal.Add(6)
	ctr.WebhookSuccess.Add(5)
	ctr.WebhookFailed.Add(1)

	if err := f.Flush(context.Background(), minute); err != nil {
		t.Fatal(err)
	}
	w := store.last(t)
	if w.ts != minute || w.instance != "eg-0" {
		t.Fatalf("written at %v by %q", w.ts, w.instance)
	}
	want := Sample{
		EventApiID: id, ProduceTotal: 5, ProduceErrors: 1, ProduceLatencyUs: 6000,
		ConsumeTotal: 2, ConsumeMessages: 9, SSEConnections: 3, SSEMessages: 4,
		WSConnections: 1, WSMessagesIn: 2, WSMessagesOut: 3,
		WebhookTotal: 6, WebhookSuccess: 5, WebhookFailed: 1,
	}
	if got := sampleOf(t, w, id); got != want {
		t.Fatalf("first flush\n got %+v\nwant %+v", got, want)
	}

	// The next minute: counters give the difference, gauges the value now.
	ctr.ProduceTotal.Add(2)
	ctr.ProduceLatency.Observe(time.Millisecond)
	ctr.SSEActive.Add(-1)
	if err := f.Flush(context.Background(), minute.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	want = Sample{EventApiID: id, ProduceTotal: 2, ProduceLatencyUs: 1000, SSEConnections: 2, WSConnections: 1}
	if got := sampleOf(t, store.last(t), id); got != want {
		t.Fatalf("second flush\n got %+v\nwant %+v", got, want)
	}
}

// A failed write loses nothing: the next flush carries it.
func TestFlushCarriesAFailedWrite(t *testing.T) {
	c := NewCollector()
	store := &fakeStore{fail: errors.New("database down")}
	f := NewFlusher(c, store, "eg-0", zap.NewNop())
	id := uuid.New()
	c.For(id).ConsumeMessages.Add(3)
	if err := f.Flush(context.Background(), minute); err == nil {
		t.Fatal("flush succeeded on a failing store")
	}
	c.For(id).ConsumeMessages.Add(4)
	store.fail = nil
	if err := f.Flush(context.Background(), minute.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := sampleOf(t, store.last(t), id).ConsumeMessages; got != 7 {
		t.Fatalf("consume_messages %d, want 7", got)
	}
	if n := len(store.writes); n != 1 {
		t.Fatalf("%d writes, want 1", n)
	}
}

// An Event API without traffic and without open sessions writes no row.
func TestFlushSkipsIdleAPIs(t *testing.T) {
	c := NewCollector()
	store := &fakeStore{}
	f := NewFlusher(c, store, "eg-0", zap.NewNop())
	busy, idle := uuid.New(), uuid.New()
	c.For(idle).ProduceTotal.Add(1)
	if err := f.Flush(context.Background(), minute); err != nil {
		t.Fatal(err)
	}
	c.For(busy).ProduceTotal.Add(1)
	if err := f.Flush(context.Background(), minute.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	w := store.last(t)
	if len(w.samples) != 1 || w.samples[0].EventApiID != busy {
		t.Fatalf("second flush wrote %+v, want only %s", w.samples, busy)
	}
	// Nothing at all: no write.
	before := len(store.writes)
	if err := f.Flush(context.Background(), minute.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(store.writes) != before {
		t.Fatal("an idle flush wrote")
	}
}

// An open session keeps its gauge in every minute's row, with no traffic.
func TestFlushKeepsOpenSessions(t *testing.T) {
	c := NewCollector()
	store := &fakeStore{}
	f := NewFlusher(c, store, "eg-0", zap.NewNop())
	id := uuid.New()
	c.For(id).WSActive.Add(2)
	for i := range 2 {
		if err := f.Flush(context.Background(), minute.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if got := sampleOf(t, store.last(t), id).WSConnections; got != 2 {
			t.Fatalf("minute %d: ws_connections %d, want 2", i, got)
		}
	}
}

func TestNextMinute(t *testing.T) {
	for _, tc := range []struct{ now, want time.Time }{
		{minute, minute.Add(time.Minute)},
		{minute.Add(time.Nanosecond), minute.Add(time.Minute)},
		{minute.Add(59 * time.Second), minute.Add(time.Minute)},
	} {
		if got := nextMinute(tc.now); !got.Equal(tc.want) {
			t.Errorf("nextMinute(%v) = %v, want %v", tc.now, got, tc.want)
		}
	}
}

// Purging runs in batches until a batch comes back short.
func TestPurgeInBatches(t *testing.T) {
	store := &fakeStore{pending: 2*purgeBatch + 5}
	f := NewFlusher(NewCollector(), store, "eg-0", zap.NewNop())
	now := time.Now()
	f.purge(context.Background(), now, 30*24*time.Hour)
	if len(store.purged) != 3 {
		t.Fatalf("%d batches, want 3", len(store.purged))
	}
	if want := now.Add(-30 * 24 * time.Hour); !store.purged[0].Equal(want) {
		t.Fatalf("purged before %v, want %v", store.purged[0], want)
	}
}

// Run writes the minute that ended, labelled with its start.
func TestRunLabelsTheMinuteThatEnded(t *testing.T) {
	c := NewCollector()
	store := &fakeStore{}
	f := NewFlusher(c, store, "eg-0", zap.NewNop())
	id := uuid.New()
	c.For(id).ProduceTotal.Add(1)
	if err := f.flushMinuteEnding(context.Background(), minute.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := store.last(t).ts; !got.Equal(minute) {
		t.Fatalf("labelled %v, want %v", got, minute)
	}
}
