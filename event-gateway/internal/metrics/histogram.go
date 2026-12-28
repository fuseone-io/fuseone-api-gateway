// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"sync/atomic"
	"time"
)

// bucketBounds are the histograms' upper bounds, from a millisecond to ten
// seconds: a broker's acknowledgement and a webhook's answer.
var bucketBounds = [...]time.Duration{
	time.Millisecond,
	2500 * time.Microsecond,
	5 * time.Millisecond,
	10 * time.Millisecond,
	25 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	time.Second,
	2500 * time.Millisecond,
	5 * time.Second,
	10 * time.Second,
}

// Histogram counts durations in bucketBounds. Its zero value is ready.
type Histogram struct {
	// counts[i] holds the observations in (bound[i-1], bound[i]]; the last
	// one, those above every bound.
	counts [len(bucketBounds) + 1]atomic.Uint64
	sumNs  atomic.Int64
}

// Observe records one duration. A negative one (a clock step) counts as 0.
func (h *Histogram) Observe(d time.Duration) {
	d = max(d, 0)
	i := 0
	for i < len(bucketBounds) && d > bucketBounds[i] {
		i++
	}
	h.counts[i].Add(1)
	h.sumNs.Add(int64(d))
}

type histogramSnapshot struct {
	// cumulative[i] counts the observations up to bucketBounds[i].
	cumulative [len(bucketBounds)]uint64
	count      uint64
	sum        time.Duration
}

// snapshot reads the histogram. The count is the buckets' total, so it
// always matches the last bucket; an observation made meanwhile may be in
// the sum and not in the buckets, or the other way round.
func (h *Histogram) snapshot() histogramSnapshot {
	var s histogramSnapshot
	var running uint64
	for i := range bucketBounds {
		running += h.counts[i].Load()
		s.cumulative[i] = running
	}
	s.count = running + h.counts[len(bucketBounds)].Load()
	s.sum = time.Duration(h.sumNs.Load())
	return s
}
