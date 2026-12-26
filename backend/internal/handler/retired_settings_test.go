// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRetiredGatewaySettingCannotReturn(t *testing.T) {
	_, repo, r, _ := credentialsHandler(t)
	w := credentialsRequest(t, r, "PUT", "/settings/apisix", gin.H{"value": gin.H{"api_key": "test-only"}})
	raw, err := repo.Get(context.Background(), "apisix")
	if err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusGone || raw != nil {
		t.Errorf("retired setting: HTTP %d, row exists=%t", w.Code, raw != nil)
	}
	w = credentialsRequest(t, r, "PUT", "/settings/general", gin.H{"value": gin.H{"site_name": "example"}})
	if w.Code != http.StatusOK {
		t.Errorf("other setting: HTTP %d", w.Code)
	}
}
