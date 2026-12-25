// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/fuseone/api-gateway/internal/sealing"
)

// The oldest format used its own "clickhouse" record. Migrate only on
// success, without leaving the old password stored in clear text.
func TestTheOldClickHouseSettingGoesWhenMigrated(t *testing.T) {
	for _, success := range []bool{false, true} {
		name := "rejected"
		if success {
			name = "accepted"
		}
		t.Run(name, func(t *testing.T) {
			_, repo, r, user := credentialsHandler(t)
			ctx := context.Background()
			const marker = "synthetic-clickhouse-value"
			data := json.RawMessage(`{"enabled":true,"addr":"clickhouse.invalid:9000","database":"test","user":"demo","password":"` + marker + `"}`)
			if err := repo.Upsert(ctx, "clickhouse", data, user); err != nil {
				t.Fatal(err)
			}
			up := promUp()
			if !success {
				up.Close()
			} else {
				defer up.Close()
			}
			code := metricsSwitchPost(ctx, r, up.URL)
			old, err := repo.Get(ctx, "clickhouse")
			if err != nil {
				t.Fatal(err)
			}
			current, err := repo.Get(ctx, "analytics_backend")
			if err != nil {
				t.Fatal(err)
			}
			if !success {
				if code == 200 || current != nil || !bytes.Contains(old, []byte(marker)) {
					t.Fatal("rejected switch must preserve original store")
				}
				return
			}
			if code != 200 {
				t.Fatalf("switch: %d", code)
			}
			var cfg AnalyticsBackendSettings
			if err := json.Unmarshal(current, &cfg); err != nil {
				t.Fatal(err)
			}
			if cfg.TraceBackend == nil || cfg.TraceBackend.Type != "clickhouse" || cfg.TraceBackend.ClickHouse == nil || !sealing.IsSealed(cfg.TraceBackend.ClickHouse.Password) {
				t.Fatal("trace ClickHouse setting not migrated with sealing enabled")
			}
			if bytes.Contains(old, []byte(marker)) {
				t.Error("new record successfully sealed but legacy clickhouse record still contains the plaintext password")
			}
		})
	}
}
