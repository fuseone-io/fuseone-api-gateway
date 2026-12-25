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
