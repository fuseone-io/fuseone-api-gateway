// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
)

// As with an unreadable analytics_backend record, keep a legacy connection
// that could not be decoded instead of deleting it during an unrelated write.
func TestUnreadableLegacySettingsAreKept(t *testing.T) {
	for _, key := range []string{"analytics_backend", "clickhouse"} {
		t.Run(key, func(t *testing.T) {
			_, repo, r, user := credentialsHandler(t)
			ctx := context.Background()
			raw := json.RawMessage(`{"enabled":true,"addr":"ch.invalid:9000","database":"traces","user":123}`)
			if key == "analytics_backend" {
				raw = json.RawMessage(`{"type":"clickhouse","clickhouse":` + string(raw) + `}`)
			}
			if err := repo.Upsert(ctx, key, raw, user); err != nil {
				t.Fatal(err)
			}
			before, err := repo.Get(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			up := promUp()
			defer up.Close()
			code := metricsSwitchPost(ctx, r, up.URL)
			after, err := repo.Get(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Errorf("unreadable %s record changed during metrics switch, status %d, deleted: %t", key, code, after == nil)
			}
		})
	}
}
