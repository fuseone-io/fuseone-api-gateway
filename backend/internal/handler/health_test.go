// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import "testing"

// /health/ready tells the gateway's status, and keeps the field it told
// before (ok or unavailable) for probes and scripts reading it.
func TestReadyTellsTheGatewayAndKeepsTheLegacyField(t *testing.T) {
	for gateway, legacy := range map[string]string{
		"healthy":   "ok",
		"degraded":  "ok",
		"unhealthy": "unavailable",
	} {
		body := readyBody(gateway)
		if body["status"] != "ok" || body["database"] != "ok" {
			t.Errorf("%s: %v", gateway, body)
		}
		if body["gateway"] != gateway || body["apisix"] != legacy {
			t.Errorf("%s: %v, want apisix %s", gateway, body, legacy)
		}
	}
}
