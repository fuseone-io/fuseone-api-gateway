// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/service"
	"github.com/fuseone/api-gateway/internal/testadmin"
)

// noEnvironments has no environment: a registry over it serves its fallback.
type noEnvironments struct{}

func (noEnvironments) GetByID(context.Context, uuid.UUID) (*model.Environment, error) {
	return nil, nil
}
func (noEnvironments) GetDefault(context.Context) (*model.Environment, error) { return nil, nil }
func (noEnvironments) List(context.Context) ([]model.Environment, error)      { return nil, nil }

// fallbackRegistry is a client registry that always serves a client of
// the Admin API at adminURL (and the Control API at controlURL, "" for
// adminURL): a test's fake.
func fallbackRegistry(adminURL, controlURL string) *service.APISIXClientRegistry {
	reg := service.NewAPISIXClientRegistry(noEnvironments{}, zap.NewNop())
	reg.SetClientFactory(nil, service.NewAPISIXClientWith(testadmin.Transport(adminURL, controlURL), zap.NewNop()))
	return reg
}
