// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// Disabled at the gateway even when a legacy import sets enabled=true.
// Values that only look truthy must still be rejected.
func TestReview128PluginMeta(t *testing.T) {
	f := newGraphQLFixture(t)
	for _, v := range []string{`false`, `"true"`, `1`, `null`} {
		api := f.apiWithPolicies(t, `[{"name":"authz-casbin","enabled":true,"config":{"_meta":{"disable":`+v+`}}}]`)
		if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil); !errors.Is(err, ErrUnsupportedPlugin) {
			t.Fatalf("disable=%s: %v", v, err)
		}
	}
	api := f.apiWithPolicies(t, `[{"name":"authz-casbin","enabled":true,"config":{"_meta":{"disable":true}}}]`)
	if _, err := f.svc.Deploy(f.ctx, api.ID, f.env, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := f.store.List(f.ctx, f.env, "routes")
	if err != nil || len(rows) != 1 {
		t.Fatalf("routes=%d err=%v", len(rows), err)
	}
	var route struct {
		Plugins map[string]struct {
			Meta struct {
				Disable bool `json:"disable"`
			} `json:"_meta"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(rows[0], &route); err != nil {
		t.Fatal(err)
	}
	if c, ok := route.Plugins["authz-casbin"]; ok && !c.Meta.Disable {
		t.Fatal("published active policy")
	}
}

func TestReview128PluginOnlyInDraft(t *testing.T) {
	f, p := newPromotionFixture(t)
	f.edit(t, func(s string) string {
		return strings.Replace(s, `"policies": []`, `"policies":[{"enabled":true,"name":"aws-lambda","config":{}}]`, 1)
	})
	if _, err := f.promotions.Execute(f.ctx, p.ID, f.user); err != nil {
		t.Fatal(err)
	}
	if got := f.list(t, f.dst, "routes"); len(got) != 1 || strings.Contains(string(got[0]), "aws-lambda") {
		t.Fatal("draft used in place of approved snapshot")
	}
	if _, err := f.apis.Deploy(f.ctx, f.api.ID, f.dst, &f.user); !errors.Is(err, ErrUnsupportedPlugin) {
		t.Fatal("draft accepted", err)
	}
}
