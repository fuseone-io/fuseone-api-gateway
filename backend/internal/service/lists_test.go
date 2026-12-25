// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestListReferencesAreTheWholeArrayItems(t *testing.T) {
	got := ListReferences(json.RawMessage(`{"plugins":{"ip-restriction":{"whitelist":["$list://a","10.0.0.1",
		{"x":["$list://b","$list://a"]}],"message":"see $list://c"}}}`))
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("references %v", got)
	}
}

func TestAResourceNamingAMissingListIsRefused(t *testing.T) {
	c, store := storeClient(t, nil)
	ctx := context.Background()
	route := json.RawMessage(`{"uri":"/a","plugins":{"ip-restriction":{"whitelist":["$list://offices"]}}}`)
	_, err := c.CreateWithID(ctx, "routes", "r1", route)
	var ge *GatewayError
	if !errors.As(err, &ge) || ge.Status != 400 || !strings.Contains(ge.Message, "list offices") {
		t.Fatalf("missing list: %v", err)
	}
	store.bucket(store.env, "lists")["offices"] = json.RawMessage(`{"id":"offices","kind":"ip","items":[]}`)
	if _, err := c.CreateWithID(ctx, "routes", "r1", route); err != nil {
		t.Fatal(err)
	}
}
