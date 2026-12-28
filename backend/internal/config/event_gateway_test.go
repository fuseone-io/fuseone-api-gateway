// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"
)

func TestEventGatewayAddresses(t *testing.T) {
	t.Setenv("JWT_SECRET", strings.Repeat("a", 64))
	t.Setenv("FUSEONE_EVENT_GATEWAY_INTERNAL_TOKEN", strings.Repeat("b", 64))
	for _, tc := range []struct{ name, route, internal, wantRoute, wantInternal string }{
		{"compose", "", "http://127.0.0.1:8090", "http://event-gateway:8090", "http://127.0.0.1:8090"},
		{"helm", "http://stage-fuseone-event-gateway:8090", "", "http://stage-fuseone-event-gateway:8090", "http://stage-fuseone-event-gateway:8090"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KAFKA_EVENT_GATEWAY_URL", tc.route)
			t.Setenv("FUSEONE_EVENT_GATEWAY_INTERNAL_URL", tc.internal)
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Kafka.EventGatewayURL != tc.wantRoute || cfg.Kafka.EventGatewayInternalURL != tc.wantInternal {
				t.Errorf("data plane %q, backend %q", cfg.Kafka.EventGatewayURL, cfg.Kafka.EventGatewayInternalURL)
			}
			if cfg.Kafka.EventGatewayToken != strings.Repeat("b", 64) {
				t.Error("internal token not loaded")
			}
		})
	}
}
