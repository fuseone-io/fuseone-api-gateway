// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// A registry which never received a store, one explicitly given nil,
// and a client constructed with nil must all reject resource requests.
func TestReviewExplicitNilStore(t *testing.T) {
	ctx := context.Background()
	id := uuid.New()
	envs := fakeEnvs{envs: map[uuid.UUID]*model.Environment{id: {ID: id, IsDefault: true, Engine: EngineFuseoneGW}}}
	reg := NewAPISIXClientRegistry(envs, zap.NewNop())
	before := reg.Fallback()
	t.Run("unconfigured", func(t *testing.T) {
		if _, err := before.List(ctx, "routes"); err == nil {
			t.Fatal("unexpected list success")
		}
	})
	reg.SetStore(nil)
	for name, client := range map[string]*APISIXClient{
		"fallback": reg.Fallback(),
		"direct":   NewStoreAdminClient(nil, id, nil, zap.NewNop()),
	} {
		t.Run(name, func(t *testing.T) {
			t.Run("list", func(t *testing.T) {
				if _, err := client.List(ctx, "routes"); err == nil {
					t.Fatal("unexpected list success")
				}
			})
			t.Run("write", func(t *testing.T) {
				if _, err := client.Update(ctx, "routes", "r1", json.RawMessage(`{"uri":"/test"}`)); err == nil {
					t.Fatal("unexpected write success")
				}
			})
		})
	}
}

type reviewUnavailableStore struct{ AdminStore }

func (reviewUnavailableStore) Entries(context.Context, uuid.UUID, string) ([]repository.Entry, error) {
	return nil, errors.New("database unavailable")
}
func (reviewUnavailableStore) Write(context.Context, uuid.UUID, repository.Write) (int64, error) {
	return 0, errors.New("database unavailable")
}

// A real lookup error must not send reads or writes to a legacy endpoint.
func TestReviewUnavailableAdminStore(t *testing.T) {
	id := uuid.New()
	var calls atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer fake.Close()
	envs := fakeEnvs{envs: map[uuid.UUID]*model.Environment{id: {ID: id, IsDefault: true, Engine: EngineFuseoneGW, AdminURL: fake.URL, ControlURL: fake.URL}}}
	ctx := context.Background()
	reg := NewAPISIXClientRegistry(envs, zap.NewNop())
	reg.SetStore(reviewUnavailableStore{newMemStore(id)})
	client, err := reg.GetClient(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []*APISIXClient{client, reg.Fallback()} {
		if _, err := c.List(ctx, "routes"); err == nil {
			t.Error("unexpected list success")
		}
		if _, err := c.Update(ctx, "routes", "r1", json.RawMessage(`{"uri":"/test"}`)); err == nil {
			t.Error("unexpected write success")
		}
		if _, err := c.GetUpstreamHealth(ctx); err == nil {
			t.Error("unexpected health success")
		}
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("legacy calls = %d", n)
	}
}
