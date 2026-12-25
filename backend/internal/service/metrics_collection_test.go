// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"sync"
	"testing"
	"time"
)

// The internal collection runs while metrics are kept by the gateway-api
// (not an external Prometheus): it stops on a switch to one, and starts
// again, fresh, on a switch back.
func TestMetricsCollectionFollowsTheMetricsBackend(t *testing.T) {
	var mu sync.Mutex
	running, starts := 0, 0
	stopped := make(chan struct{}, 4)
	c := NewMetricsCollection(context.Background(), func(ctx context.Context) {
		mu.Lock()
		running++
		starts++
		mu.Unlock()
		<-ctx.Done()
		mu.Lock()
		running--
		mu.Unlock()
		stopped <- struct{}{}
	})
	state := func() (int, int) {
		mu.Lock()
		defer mu.Unlock()
		return running, starts
	}
	eventually := func(wantRunning, wantStarts int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			r, s := state()
			if r == wantRunning && s == wantStarts {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("running %d starts %d, want %d %d", r, s, wantRunning, wantStarts)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	c.Set(false)
	c.Set(false) // already running: not twice
	eventually(1, 1)
	c.Set(true)
	<-stopped
	eventually(0, 1)
	c.Set(false)
	eventually(1, 2)
	c.Stop()
	<-stopped
	eventually(0, 2)
}
