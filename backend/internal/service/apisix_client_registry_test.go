// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
)

type fakeEnvs struct {
	envs map[uuid.UUID]*model.Environment
}

func (f fakeEnvs) GetByID(_ context.Context, id uuid.UUID) (*model.Environment, error) {
	return f.envs[id], nil
}
func (f fakeEnvs) GetDefault(context.Context) (*model.Environment, error) {
	for _, e := range f.envs {
		if e.IsDefault {
			return e, nil
		}
	}
	return nil, nil
}
func (f fakeEnvs) List(context.Context) ([]model.Environment, error) { return nil, nil }

func TestRegistryClientsRecordUnderTheirEnvironment(t *testing.T) {
	srv := httptest.NewServer(&fakeAdmin{objs: map[string]map[string]any{}})
	defer srv.Close()
	def, other := uuid.New(), uuid.New()
	envs := fakeEnvs{envs: map[uuid.UUID]*model.Environment{
		def:   {ID: def, IsDefault: true, AdminURL: srv.URL},
		other: {ID: other, AdminURL: srv.URL},
	}}
	reg := NewAPISIXClientRegistry(envs, &config.APISIXConfig{AdminURL: srv.URL}, zap.NewNop())
	rec := &fakeRecorder{}
	reg.SetRecorder(rec)
	ctx := context.Background()

	c, err := reg.GetClient(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateWithID(ctx, "routes", "a", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	// The config.yaml client serves background work on the default environment.
	if _, err := reg.Fallback().CreateWithID(ctx, "global_rules", "g", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if len(rec.got) != 2 {
		t.Fatalf("recorded %+v", rec.got)
	}
	if rec.got[0].env != other || rec.got[1].env != def {
		t.Fatalf("environments: %v, %v (want %v, %v)", rec.got[0].env, rec.got[1].env, other, def)
	}
}
