// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"testing"

	"go.uber.org/zap"
)

// A switch of the metrics backend is told to who follows it (the internal
// collection), with whether the new one is external.
func TestTheProxyTellsMetricsBackendSwitches(t *testing.T) {
	fake := &promFake{}
	srv := fake.server(t)
	p := NewAnalyticsProxy(nil, zap.NewNop())
	var told []bool
	p.OnMetricsSwitch(func(external bool) { told = append(told, external) })
	if err := p.SwitchMetricsToPrometheus(context.Background(), BackendPrometheus, srv.URL, "", "", nil); err != nil {
		t.Fatal(err)
	}
	p.SwitchMetricsToPostgreSQL()
	if len(told) != 2 || !told[0] || told[1] {
		t.Fatalf("told %v, want [true false]", told)
	}
}

// A backend connected is not in use until published.
func TestACandidateIsInUseOnlyOncePublished(t *testing.T) {
	ctx := context.Background()
	fake := &promFake{}
	srv := fake.server(t)
	p := NewAnalyticsProxy(nil, zap.NewNop())
	var told []bool
	p.OnMetricsSwitch(func(external bool) { told = append(told, external) })

	c, err := p.ConnectMetrics(ctx, BackendTarget{Type: BackendPrometheus, URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if p.CurrentMetricsType() != BackendPostgreSQL || len(told) != 0 {
		t.Fatalf("connecting switched: %s, told %v", p.CurrentMetricsType(), told)
	}
	p.Publish(c)
	if p.CurrentMetricsType() != BackendPrometheus || len(told) != 1 || !told[0] {
		t.Fatalf("published: %s, told %v", p.CurrentMetricsType(), told)
	}

	// a backend that does not answer is no candidate
	srv.Close()
	if _, err := p.ConnectMetrics(ctx, BackendTarget{Type: BackendPrometheus, URL: srv.URL}); err == nil {
		t.Fatal("connected to a closed server")
	}
	// traces are not kept in Prometheus
	if _, err := p.ConnectTrace(ctx, BackendTarget{Type: BackendPrometheus, URL: srv.URL}); err == nil {
		t.Fatal("a Prometheus trace backend")
	}
	// PostgreSQL needs no connection
	c, err = p.ConnectBoth(ctx, BackendTarget{Type: BackendPostgreSQL})
	if err != nil {
		t.Fatal(err)
	}
	if p.CurrentMetricsType() != BackendPrometheus {
		t.Fatal("connecting switched")
	}
	p.Publish(c)
	if p.CurrentMetricsType() != BackendPostgreSQL || p.CurrentTraceType() != BackendPostgreSQL {
		t.Fatalf("published: %s %s", p.CurrentTraceType(), p.CurrentMetricsType())
	}
	// a candidate let go is no error
	c.Discard()
}
