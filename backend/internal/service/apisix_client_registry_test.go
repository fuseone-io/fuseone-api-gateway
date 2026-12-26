// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"

	"github.com/google/uuid"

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
