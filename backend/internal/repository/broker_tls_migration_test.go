// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"testing"

	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/migrations"
)

// The clients used SASL when a connection had a mechanism, a username and a
// password, whatever its protocol, written in any case. Those under PLAINTEXT or SSL get the
// protocol that says so; SASL settings the clients did not use are cleared,
// as the API does on save. Running it again changes nothing.
func TestBrokerTLSMigrationFixesSASLProtocols(t *testing.T) {
	ctx := context.Background()
	pool, _ := testdb.Pool(t)
	sql, err := migrations.FS.ReadFile("000056_broker_tls.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		proto            string
		mech, user, pass any // nil is NULL
		want             string
		keepsSASL        bool
	}
	rows := map[string]row{
		"plain-sasl":      {"PLAINTEXT", "PLAIN", "u", "p", "SASL_PLAINTEXT", true},
		"ssl-sasl":        {"SSL", "SCRAM-SHA-256", "u", "p", "SASL_SSL", true},
		"plain":           {"PLAINTEXT", nil, nil, nil, "PLAINTEXT", false},
		"ssl":             {"SSL", nil, nil, nil, "SSL", false},
		"sasl-ssl":        {"SASL_SSL", "PLAIN", "u", "p", "SASL_SSL", true},
		"blank-mech":      {"PLAINTEXT", " ", "u", "p", "PLAINTEXT", false},
		"mech-only":       {"PLAINTEXT", "PLAIN", nil, nil, "PLAINTEXT", false},
		"empty-password":  {"SSL", "PLAIN", "u", "", "SSL", false},
		"leftover-user":   {"PLAINTEXT", nil, "u", "p", "PLAINTEXT", false},
		"sasl-incomplete": {"SASL_PLAINTEXT", "PLAIN", "u", nil, "SASL_PLAINTEXT", true},
		"lowercase":       {" sasl_ssl", "PLAIN", "u", "p", "SASL_SSL", true},
		"lowercase-sasl":  {"plaintext", "PLAIN", "u", "p", "SASL_PLAINTEXT", true},
	}
	for name, r := range rows {
		if _, err := pool.Exec(ctx, `INSERT INTO kafka_connections(name, brokers, security_protocol, sasl_mechanism, sasl_username, sasl_password)
			VALUES ($1, '{k:1}', $2, $3, $4, $5)`, name, r.proto, r.mech, r.user, r.pass); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}
	for name, r := range rows {
		var got string
		var mech, user, pass *string
		if err := pool.QueryRow(ctx, `SELECT security_protocol, sasl_mechanism, sasl_username, sasl_password
			FROM kafka_connections WHERE name = $1`, name).Scan(&got, &mech, &user, &pass); err != nil {
			t.Fatal(err)
		}
		if got != r.want {
			t.Errorf("%s: %s, want %s", name, got, r.want)
		}
		cleared := mech == nil && user == nil && pass == nil
		if r.keepsSASL == cleared {
			t.Errorf("%s: SASL settings cleared=%v, want %v", name, cleared, !r.keepsSASL)
		}
	}
}
