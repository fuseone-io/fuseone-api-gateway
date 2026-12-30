// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/model"
)

var errAPITokensNotImplemented = errors.New("not implemented")

// APITokenRepository keeps API tokens. Not implemented yet.
type APITokenRepository struct {
	pool *pgxpool.Pool
}

func NewAPITokenRepository(pool *pgxpool.Pool) *APITokenRepository {
	return &APITokenRepository{pool: pool}
}

func (r *APITokenRepository) AuthenticateToken(ctx context.Context, token, ip string) (*model.APITokenIdentity, error) {
	return nil, errAPITokensNotImplemented
}

func (r *APITokenRepository) Get(ctx context.Context, id uuid.UUID) (*model.APIToken, error) {
	return nil, errAPITokensNotImplemented
}
