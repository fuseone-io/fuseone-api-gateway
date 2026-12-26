// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import "testing"

// /health/ready tells the gateway's status; the field named after the
// older gateway is gone.
func TestReadyTellsTheGateway(t *testing.T) {
	for _, gateway := range []string{"healthy", "degraded", "unhealthy"} {
		body := readyBody(gateway)
		if body["status"] != "ok" || body["database"] != "ok" || body["gateway"] != gateway {
			t.Errorf("%s: %v", gateway, body)
		}
		if _, ok := body["apisix"]; ok {
			t.Errorf("%s: still tells apisix: %v", gateway, body)
		}
	}
}
