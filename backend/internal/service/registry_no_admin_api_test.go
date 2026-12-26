// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/testadmin"
)

// The registry answers from the gateway store alone. An environment's
// admin_url and control_url, left over from APISIX, are never dialled,
// with or without a store, and nothing in the configuration names one.
func TestRegistryNeverDialsAnAdminAPI(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"list":[],"total":0}`))
	}))
	defer srv.Close()

	id := uuid.New()
	envs := fakeEnvs{envs: map[uuid.UUID]*model.Environment{id: {
		ID: id, Slug: "default", IsDefault: true, Engine: EngineFuseoneGW,
		AdminURL: srv.URL, ControlURL: srv.URL, APIKey: "k",
	}}}
	ctx := context.Background()

	t.Run("without a store", func(t *testing.T) {
		reg := NewAPISIXClientRegistry(envs, zap.NewNop())
		if client, err := reg.GetClient(ctx, id); err == nil {
			if _, err := client.List(ctx, "routes"); err == nil {
				t.Error("listed routes without a store")
			}
			if _, err := client.GetUpstreamHealth(ctx); err == nil {
				t.Error("read upstream health without a store")
			}
		}
		if _, err := reg.Fallback().List(ctx, "routes"); err == nil {
			t.Error("the fallback listed routes without a store")
		}
	})

	t.Run("with a store", func(t *testing.T) {
		reg := NewAPISIXClientRegistry(envs, zap.NewNop())
		reg.SetStore(newMemStore(id))
		client, err := reg.GetClient(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.List(ctx, "routes"); err != nil {
			t.Fatal(err)
		}
		if _, err := reg.Fallback().List(ctx, "routes"); err != nil {
			t.Fatal(err)
		}
	})

	if n := calls.Load(); n != 0 {
		t.Errorf("sent %d requests to the environment's admin or control URL", n)
	}
}

// adminAPIs makes reg build each environment's client on a fake Admin API
// at the environment's admin_url (and control_url), for tests that stand
// one in without a store.
func adminAPIs(reg *APISIXClientRegistry) *APISIXClientRegistry {
	reg.SetClientFactory(func(env model.Environment) *APISIXClient {
		return NewAPISIXClientWith(testadmin.Transport(env.AdminURL, env.ControlURL), zap.NewNop())
	}, nil)
	return reg
}
