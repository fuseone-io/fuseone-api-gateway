// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
)

type fakePurger struct {
	mu     sync.Mutex
	left   int64
	before []time.Time
	err    error
}

func (f *fakePurger) PurgeCompleted(_ context.Context, before time.Time, limit int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.before = append(f.before, before)
	if f.err != nil {
		return 0, f.err
	}
	n := min(f.left, int64(limit))
	f.left -= n
	return n, nil
}

// A sweep deletes in batches until a batch comes back short, everything
// that finished before the retention.
func TestPurgeSweepsInBatches(t *testing.T) {
	f := &fakePurger{left: 2*purgeBatch + 3}
	start := time.Now()
	purgeOnce(context.Background(), f, 7*24*time.Hour, zap.NewNop())
	if f.left != 0 || len(f.before) != 3 {
		t.Fatalf("%d left after %d batches", f.left, len(f.before))
	}
	if cut := start.Sub(f.before[0]); cut < 7*24*time.Hour-time.Minute || cut > 7*24*time.Hour {
		t.Fatalf("cut-off %s ago, want 7 days", cut)
	}

	f = &fakePurger{left: 10, err: errors.New("database down")}
	purgeOnce(context.Background(), f, time.Hour, zap.NewNop())
	if len(f.before) != 1 {
		t.Fatalf("%d batches after an error, want 1", len(f.before))
	}
}

// RunJanitor sweeps at once, then on each tick, until ctx ends.
func TestRunJanitor(t *testing.T) {
	f := &fakePurger{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { runJanitor(ctx, f, time.Hour, 10*time.Millisecond, zap.NewNop()); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		n := len(f.before)
		f.mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the janitor did not sweep twice")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}
