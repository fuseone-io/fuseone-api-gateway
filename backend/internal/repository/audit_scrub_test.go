// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"strings"
	"testing"

	"github.com/fuseone/api-gateway/migrations"
)

// Migration 39 removes the values earlier versions recorded in the audit
// log (certificate keys, credentials, plugin settings).
func TestOldAuditEntriesLoseTheirValues(t *testing.T) {
	pool, _ := testPool(t)
	ctx := context.Background()
	insert := func(kind, details string) {
		t.Helper()
		if _, err := pool.Exec(ctx,
			`INSERT INTO audit_logs (user_id, user_name, action, resource_type, details, status, error_message)
			 SELECT id, 'admin', 'UPDATE', $1, $2, 'error', 'APISIX error (400): SECRET-echoed' FROM users LIMIT 1`,
			kind, details); err != nil {
			t.Fatal(err)
		}
	}
	insert("ssls", `{"cert":"C","key":"SECRET-key","snis":["a.example.com"]}`)
	insert("consumers", `{"username":"alice","plugins":{"key-auth":{"key":"SECRET-apikey"}}}`)
	insert("secrets", `"SECRET-not-an-object"`)
	insert("secret_manager", `{"name":"example","type":"vault"}`)
	insert("platform_flows", `{"id":"f","plugins":{"limit-count":{"redis_password":"SECRET-redis"}}}`)
	insert("user", `{"note":"kept"}`)

	up, err := migrations.FS.ReadFile("000039_audit_without_values.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(up)); err != nil {
		t.Fatalf("migration: %v", err)
	}

	rows, err := pool.Query(ctx, `SELECT resource_type, details::text || error_message FROM audit_logs WHERE resource_type <> 'user' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var kind, details string
		if err := rows.Scan(&kind, &details); err != nil {
			t.Fatal(err)
		}
		got[kind] = details
	}
	for kind, d := range got {
		if strings.Contains(d, "SECRET") {
			t.Errorf("%s keeps a value: %s", kind, d)
		}
	}
	if got["ssls"] != `{"fields": ["cert", "key", "snis"], "redacted": true}redacted` {
		t.Errorf("ssls: %s", got["ssls"])
	}
	if got["secrets"] != `{"fields": [], "redacted": true}redacted` {
		t.Errorf("secrets: %s", got["secrets"])
	}
	var message string
	if err := pool.QueryRow(ctx, `SELECT error_message FROM audit_logs WHERE resource_type = 'secret_manager'`).Scan(&message); err != nil {
		t.Fatal(err)
	}
	if message != "redacted" {
		t.Error("expected the legacy secret manager error message to be redacted")
	}
	var user string
	if err := pool.QueryRow(ctx, `SELECT details::text || error_message FROM audit_logs WHERE resource_type = 'user'`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if user != `{"note": "kept"}APISIX error (400): SECRET-echoed` {
		t.Errorf("other entries change: %s", user)
	}
}
