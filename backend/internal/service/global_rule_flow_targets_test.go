// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestGlobalRuleWritesLeaveAnIndependentFlowAlone(t *testing.T) {
	for _, op := range []string{"convert", "put", "post", "delete"} {
		t.Run(op, func(t *testing.T) {
			c, store := storeClient(t, nil)
			ctx := context.Background()
			const original = `{"id":"global-7","name":"Manual","stage":"post","plugins":{"cors":{}}}`
			flows := store.bucket(store.env, "platform_flows")
			flows["global-7"] = json.RawMessage(original)
			rule := json.RawMessage(`{"id":"7","plugins":{"request-id":{}}}`)
			switch op {
			case "convert":
				store.bucket(store.env, "global_rules")["7"] = rule
				_, _ = ConvertGlobalRules(ctx, store, store.env)
			case "put":
				_, _ = c.CreateWithID(ctx, "global_rules", "7", rule)
			case "post":
				_, _ = c.Create(ctx, "global_rules", rule)
			case "delete":
				_ = c.Delete(ctx, "global_rules", "7")
			}
			if string(flows["global-7"]) != original {
				t.Fatalf("manual flow changed: %s", flows["global-7"])
			}
		})
	}
}

func TestConvertingRulesThatShareAFlowIDIsRefused(t *testing.T) {
	for _, ids := range [][2]string{{"edge rule", "edge-rule"}, {strings.Repeat("x", 57) + "1", strings.Repeat("x", 57) + "2"}} {
		_, s := storeClient(t, nil)
		rules := s.bucket(s.env, "global_rules")
		rules[ids[0]] = json.RawMessage(`{"plugins":{"request-id":{}}}`)
		rules[ids[1]] = json.RawMessage(`{"plugins":{"cors":{}}}`)
		n, err := ConvertGlobalRules(context.Background(), s, s.env)
		if err != nil && len(rules) == 2 && s.writes == 0 {
			continue
		}
		if n != 2 || len(s.bucket(s.env, "platform_flows")) != 2 {
			t.Errorf("IDs %v: reported %d conversions, retained %d flows and %d rules", ids, n, len(s.bucket(s.env, "platform_flows")), len(rules))
		}
	}
}

func TestPostingAnExistingGlobalRuleIsAConflict(t *testing.T) {
	c, s := storeClient(t, nil)
	ctx := context.Background()
	v := json.RawMessage(`{"id":"test","plugins":{"cors":{}}}`)
	if _, err := c.Create(ctx, "global_rules", v); err != nil {
		t.Fatal(err)
	}
	w := s.writes
	if _, err := c.Create(ctx, "global_rules", json.RawMessage(`{"id":"test","plugins":{}}`)); err == nil || s.writes != w {
		t.Fatal("duplicate POST accepted")
	}
}
