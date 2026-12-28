// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fuseone/api-gateway/internal/testdb"
	"github.com/fuseone/api-gateway/migrations"
)

// The Event Gateway reloads a connection's Event APIs when the connection
// is edited or deleted: each change notifies kafka_connection_changed with
// the connection's id. A new connection has no Event APIs yet, and an
// update that changes nothing notifies nothing.
func TestKafkaConnectionChangesNotifyTheEventGateway(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, dsn := testdb.Pool(t)
	listener, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close(context.Background())
	if _, err := listener.Exec(ctx, "LISTEN kafka_connection_changed"); err != nil {
		t.Fatal(err)
	}
	expect := func(stage, want string) {
		t.Helper()
		wait, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		n, err := listener.WaitForNotification(wait)
		if err != nil {
			t.Fatalf("%s: no notification: %v", stage, err)
		}
		if n.Payload != want {
			t.Fatalf("%s: payload %q, want %q", stage, n.Payload, want)
		}
	}
	quiet := func(stage string) {
		t.Helper()
		wait, stop := context.WithTimeout(ctx, 300*time.Millisecond)
		defer stop()
		if n, err := listener.WaitForNotification(wait); err == nil {
			t.Fatalf("%s: notified %q", stage, n.Payload)
		}
	}

	var id string
	if err := pool.QueryRow(ctx, `INSERT INTO kafka_connections(name, brokers) VALUES ('orders', '{k:9092}') RETURNING id::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	quiet("insert")
	if _, err := pool.Exec(ctx, `UPDATE kafka_connections SET brokers = '{k2:9092}' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	expect("update", id)
	if _, err := pool.Exec(ctx, `UPDATE kafka_connections SET name = name WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	quiet("update without changes")
	if _, err := pool.Exec(ctx, `UPDATE kafka_connections SET is_active = false WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	expect("deactivate", id)
	if _, err := pool.Exec(ctx, `DELETE FROM kafka_connections WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	expect("delete", id)

	down, err := migrations.FS.ReadFile("000058_kafka_connection_notify.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(down)); err != nil {
		t.Fatalf("down: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO kafka_connections(name, brokers) VALUES ('after-down', '{k:9092}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE kafka_connections SET brokers = '{k3:9092}'`); err != nil {
		t.Fatal(err)
	}
	quiet("after the down migration")
}
