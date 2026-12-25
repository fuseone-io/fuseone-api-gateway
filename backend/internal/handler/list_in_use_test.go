// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/json"
	"testing"
)

func TestOnlyPluginArrayItemsKeepAListInUse(t *testing.T) {
	list := func(kind string) ([]json.RawMessage, error) {
		if kind == "routes" {
			return []json.RawMessage{json.RawMessage(`{"id":"r","desc":"$list://offices","plugins":{"ip-restriction":{"message":"$list://offices","blacklist":["192.0.2.1"]}}}`)}, nil
		}
		return nil, nil
	}
	if reason, err := listInUse(list, "offices"); reason != "" || err != nil {
		t.Fatalf("%q %v", reason, err)
	}
}
