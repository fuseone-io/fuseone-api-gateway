// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import "github.com/jackc/pgx/v5/pgxpool"

// ServiceAccountRepository keeps service accounts: accounts of kind service.
type ServiceAccountRepository struct {
	pool *pgxpool.Pool
}

func NewServiceAccountRepository(pool *pgxpool.Pool) *ServiceAccountRepository {
	return &ServiceAccountRepository{pool: pool}
}
