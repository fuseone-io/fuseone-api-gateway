// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	dto "github.com/prometheus/client_model/go"

	"github.com/fuseone/api-gateway/internal/gatewaymetrics"
)

// scraped is what one metrics endpoint showed, or why it could not be read.
type scraped struct {
	url      string
	families map[string]*dto.MetricFamily
	err      error
}

// scrapeSources reads each endpoint of a comma-separated list on its own.
// The list names independent gateways (replicas of a data plane): their
// counters are added. Never list two that see the same requests, such as
// a gateway and the one it mirrors traffic to: each would count them.
func scrapeSources(ctx context.Context, client *http.Client, urls string) []scraped {
	var out []scraped
	for _, u := range gatewaymetrics.Sources(urls) {
		families, err := scrapeOne(ctx, client, gatewaymetrics.URL(u))
		out = append(out, scraped{url: u, families: families, err: err})
	}
	return out
}

// counters holds each counter's last value, per source, to take deltas
// from. A source's counters are its own: replicas with the same labels do
// not share a base. A source read for the first time is only a base (its
// past is not one minute's traffic); one that could not be read keeps its
// base until it is read again; a series no longer shown is forgotten.
type counters struct {
	prev, next map[string]float64
	seen       map[string]bool
	src        string
	skip       bool
}

func (c *counters) begin() {
	c.next = make(map[string]float64)
	if c.seen == nil {
		c.seen = make(map[string]bool)
	}
}

// source starts reading the counters of src.
func (c *counters) source(src string) {
	c.src = src
	c.skip = !c.seen[src]
}

// keep carries the base of a source that could not be read.
func (c *counters) keep(src string) {
	prefix := src + "\x00"
	for k, v := range c.prev {
		if strings.HasPrefix(k, prefix) {
			c.next[k] = v
		}
	}
}

// end makes what was read the base for the next scrape.
func (c *counters) end(sources []scraped) {
	for _, s := range sources {
		if s.err == nil {
			c.seen[s.url] = true
		}
	}
	c.prev, c.next = c.next, nil
}

func (c *counters) key(k string) string { return c.src + "\x00" + k }

// record keeps v as k's value without taking a delta.
func (c *counters) record(k string, v float64) { c.next[c.key(k)] = v }

// last is k's value at the previous scrape of this source.
func (c *counters) last(k string) (float64, bool) {
	v, ok := c.prev[c.key(k)]
	return v, ok
}

// delta records v and gives what k grew by: all of v when the counter is
// new or went down (its process restarted), nothing on a first read.
func (c *counters) delta(k string, v float64) float64 {
	c.record(k, v)
	if c.skip {
		return 0
	}
	prev, ok := c.last(k)
	if !ok || v < prev {
		return v
	}
	return v - prev
}

// sourceErrors reports the sources that could not be read, if any.
func sourceErrors(sources []scraped) error {
	var errs []error
	for _, s := range sources {
		if s.err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.url, s.err))
		}
	}
	return errors.Join(errs...)
}
