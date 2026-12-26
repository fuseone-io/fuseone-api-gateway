// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/testadmin"
)

// The registry answers from the gateway store alone: without one, its
// clients refuse, and nothing in the configuration names an Admin API.
func TestRegistryNeverDialsAnAdminAPI(t *testing.T) {
	id := uuid.New()
	envs := fakeEnvs{envs: map[uuid.UUID]*model.Environment{id: {
		ID: id, Slug: "default", IsDefault: true, Engine: EngineFuseoneGW,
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
}

// adminAPIs makes reg build each environment's client on the fake Admin
// API at url, for tests that stand one in without a store.
func adminAPIs(reg *APISIXClientRegistry, url string) *APISIXClientRegistry {
	reg.SetClientFactory(func(model.Environment) *APISIXClient {
		return NewAPISIXClientWith(testadmin.Transport(url, ""), zap.NewNop())
	}, nil)
	return reg
}
