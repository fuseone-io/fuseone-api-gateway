// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Commit the next revision through a separate pool between the two resource
// queries. This exercises ReadAll even when BackupStore no longer uses Entries.
type readAllSwitch struct {
	change   func()
	switched bool
}

func (s *readAllSwitch) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if !s.switched && strings.Contains(q.SQL, "FROM gateway_resources") && len(q.Args) == 2 && q.Args[1] == "upstreams" {
		s.switched = true
		s.change()
	}
	return ctx
}
func (*readAllSwitch) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestReadAllKeepsTheFirstRevisionDuringConcurrentChanges(t *testing.T) {
	pool, _ := testPool(t)
	env := newEnv(t, pool, "consistent")
	writer := NewGatewayConfigRepository(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := writer.Put(ctx, env, "upstreams", "blue", raw(`{"id":"blue"}`)); err != nil {
		t.Fatal(err)
	}
	revision, err := writer.Put(ctx, env, "routes", "one", raw(`{"id":"one","upstream_id":"blue"}`))
	if err != nil {
		t.Fatal(err)
	}
	tr := &readAllSwitch{change: func() {
		_, err := writer.Batch(ctx, env, func(BatchReader) ([]Write, error) {
			return []Write{
				{Kind: "upstreams", ID: "blue", Delete: true},
				{Kind: "upstreams", ID: "green", Value: raw(`{"id":"green"}`)},
				{Kind: "routes", ID: "one", Value: raw(`{"id":"one","upstream_id":"green"}`)},
			}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = tr
	reader, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	all, rev, err := NewGatewayConfigRepository(reader).ReadAll(ctx, env, []string{"routes", "upstreams"})
	if err != nil {
		t.Fatal(err)
	}
	current, err := writer.Revision(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	if !tr.switched || current != revision+1 || rev != revision || len(all["upstreams"]) != 1 || all["upstreams"][0].ID != "blue" || len(all["routes"]) != 1 || !strings.Contains(string(all["routes"][0].Value), "blue") {
		t.Fatalf("switched=%v read=%d expected=%d latest=%d inconsistent result", tr.switched, rev, revision, current)
	}
}
