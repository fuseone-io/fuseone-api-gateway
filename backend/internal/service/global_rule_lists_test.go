// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"testing"
)

func TestAGlobalRuleNamingAMissingListIsRefused(t *testing.T) {
	c, s := storeClient(t, nil)
	if _, err := c.CreateWithID(context.Background(), "global_rules", "7", json.RawMessage(`{"plugins":{"ip-restriction":{"whitelist":["$list://missing"]}}}`)); err == nil || len(s.bucket(s.env, "platform_flows")) != 0 {
		t.Fatal("global rule accepted with nonexistent list")
	}
}
