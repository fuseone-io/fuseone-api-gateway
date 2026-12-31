// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
	"github.com/fuseone/api-gateway/internal/sealing"
	"github.com/fuseone/api-gateway/internal/testdb"
)

// Commit a second edit just after the first transaction becomes visible.
type afterEdit struct{ run func() }

func (*afterEdit) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}
func (a *afterEdit) TraceQueryEnd(_ context.Context, conn *pgx.Conn, q pgx.TraceQueryEndData) {
	if a.run != nil && conn.PgConn().TxStatus() == 'I' && (q.CommandTag.Update() || q.CommandTag.String() == "COMMIT") {
		run := a.run
		a.run = nil
		run()
	}
}

func TestAPIEditResultBelongsToItsOwnWrite(t *testing.T) {
	db, _ := testdb.Pool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	repo := repository.NewApiDefinitionRepository(db)
	d := &model.ApiDefinition{Name: "start", Definition: json.RawMessage(`{}`), SyncStatus: "draft", Version: "v1", LifecycleStatus: model.LifecycleDraft}
	if err := repo.Create(ctx, d); err != nil {
		t.Fatal(err)
	}
	var secondErr error
	tracer := &afterEdit{run: func() { secondErr = repo.Update(ctx, d.ID, "second", "", d.Definition, "draft") }}
	cfg := db.Config()
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	svc := NewApiDefinitionService(repository.NewApiDefinitionRepository(pool), nil, nil, nil, zap.NewNop())
	got, changed, err := svc.Replace(ctx, d.ID, &model.UpdateApiDefinitionRequest{Name: "first", Definition: d.Definition})
	if err != nil || !changed || got == nil {
		t.Fatalf("changed=%t err=%v", changed, err)
	}
	if secondErr != nil || tracer.run != nil {
		t.Fatalf("second writer did not commit: %v", secondErr)
	}
	if got.Name != "first" {
		t.Errorf("first writer received %q", got.Name)
	}
}

func TestStoreAdminPreservesNumbersAcrossSealing(t *testing.T) {
	sealer := sealing.New("test-passphrase-for-the-store-admin")
	c, store := storeClient(t, sealer)
	ctx := context.Background()
	for _, tc := range []struct{ kind, id, stored, key, body string }{
		{"ssls", "s", "ssls", "s", `{"cert":"CERT","key":"PRIVATE","n":9007199254740993}`},
		{"secrets/vault", "v", "secrets", "vault/v", `{"token":"TEST","n":9007199254740993}`},
	} {
		if _, err := c.CreateWithID(ctx, tc.kind, tc.id, json.RawMessage(tc.body)); err != nil {
			t.Fatal(err)
		}
		raw := store.kinds[tc.stored][tc.key]
		snap, err := json.Marshal(map[string][]json.RawMessage{tc.stored: {raw}})
		if err != nil {
			t.Fatal(err)
		}
		out, problems := sealer.OpenSnapshot(snap)
		if len(problems) != 0 || !bytes.Contains(raw, []byte("9007199254740993")) || !bytes.Contains(out, []byte("9007199254740993")) {
			t.Errorf("%s: lost precision while sealing or reopening", tc.kind)
		}
	}
}

// jsonb spells exponents in decimal and keeps fractional scale.
func TestRepeatUpsertRecognizesPostgresNumbers(t *testing.T) {
	a := &storeAdmin{}
	for _, p := range []struct {
		sent, stored string
		want         bool
	}{
		{"1e-4", "0.0001", true}, {"1.00E+1", "10.0", true}, {"-0.00", "0.00", true}, {"10e-1", "1.0", true}, {"1.0e0", "1", false}, {"1", "1.0", false},
	} {
		doc := func(s string) json.RawMessage { return json.RawMessage(`{"n":` + s + `}`) }
		if a.unchanged(doc(p.stored), doc(p.sent)) != p.want {
			t.Errorf("compared %s and %s incorrectly", p.sent, p.stored)
		}
	}
}
