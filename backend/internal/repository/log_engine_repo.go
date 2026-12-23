// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// LogEngine is where an environment's access logs are read.
type LogEngine struct {
	EnvironmentID uuid.UUID
	// "none" or "logstore".
	Engine string
	// Base URL of `fuseone-gw logs serve`.
	URL string
	// Bearer token, encrypted; nil when none.
	Token []byte
	// The log store's environment folder; empty: the environment's slug.
	StoreEnvironment string
	UpdatedAt        time.Time
}

type LogEngineRepository struct {
	pool *pgxpool.Pool
}

func NewLogEngineRepository(pool *pgxpool.Pool) *LogEngineRepository {
	return &LogEngineRepository{pool: pool}
}

// Get answers the environment's engine, or nil when none was set.
func (r *LogEngineRepository) Get(ctx context.Context, env uuid.UUID) (*LogEngine, error) {
	e := LogEngine{EnvironmentID: env}
	err := r.pool.QueryRow(ctx, `SELECT engine, url, token, store_environment, updated_at
		FROM environment_log_engines WHERE environment_id = $1`, env).
		Scan(&e.Engine, &e.URL, &e.Token, &e.StoreEnvironment, &e.UpdatedAt)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// Put sets the environment's engine.
func (r *LogEngineRepository) Put(ctx context.Context, e *LogEngine) error {
	return r.pool.QueryRow(ctx, `INSERT INTO environment_log_engines
		(environment_id, engine, url, token, store_environment, updated_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (environment_id) DO UPDATE SET engine = $2, url = $3, token = $4,
			store_environment = $5, updated_at = NOW()
		RETURNING updated_at`,
		e.EnvironmentID, e.Engine, e.URL, e.Token, e.StoreEnvironment).Scan(&e.UpdatedAt)
}
