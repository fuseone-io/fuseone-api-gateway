// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/fuseone/api-gateway/internal/service"
)

// A write refused to keep an API's plans in force is a conflict on both
// APIs, with the store's code, where any other refusal of the legacy API
// stays a gateway error.
func TestAPlansConflictIsAConflictOnBothAPIs(t *testing.T) {
	refusal := &service.GatewayError{Status: http.StatusConflict, Code: "OVERLAPPING_ROUTE",
		Message: "a route overlaps a route of an API protected by plans",
		Details: []service.AdhesionBlocker{{Code: service.BlockOverlappingRoute, Resource: "routes/x"}}}
	for _, versioned := range []bool{false, true} {
		h := &APISIXResourceHandler{resourceName: "routes", versioned: versioned}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("PUT", "/api/apisix/routes/x", nil)
		h.failed(c, "APISIX_ERROR", refusal)
		var resp struct {
			Error struct {
				Code    string            `json:"code"`
				Details []json.RawMessage `json:"details"`
			} `json:"error"`
		}
		if w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &resp) != nil ||
			resp.Error.Code != "OVERLAPPING_ROUTE" || len(resp.Error.Details) != 1 {
			t.Fatalf("versioned %v: %d %s", versioned, w.Code, w.Body.String())
		}
	}
	h := &APISIXResourceHandler{resourceName: "routes"}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("PUT", "/api/apisix/routes/x", nil)
	h.failed(c, "APISIX_ERROR", &service.GatewayError{Status: http.StatusBadRequest, Message: "bad"})
	if w.Code != http.StatusBadGateway {
		t.Fatalf("legacy refusal: %d", w.Code)
	}
}
