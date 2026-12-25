// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type SettingsRepository struct {
	pool *pgxpool.Pool
}

func NewSettingsRepository(pool *pgxpool.Pool) *SettingsRepository {
	return &SettingsRepository{pool: pool}
}

// Get returns the JSON value for a setting key.
func (r *SettingsRepository) Get(ctx context.Context, key string) (json.RawMessage, error) {
	var value json.RawMessage
	err := r.pool.QueryRow(ctx, "SELECT value FROM system_settings WHERE key = $1", key).Scan(&value)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting setting %s: %w", key, err)
	}
	return value, nil
}

// SettingsChannel is the LISTEN/NOTIFY channel announcing a setting
// written, its key as payload, once committed.
const SettingsChannel = "system_settings"

// Upsert inserts or updates a setting.
func (r *SettingsRepository) Upsert(ctx context.Context, key string, value json.RawMessage, updatedBy uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("upserting setting %s: %w", key, err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`INSERT INTO system_settings (key, value, updated_by, updated_at)
		 VALUES ($1, $2, $3, NOW())
		 ON CONFLICT (key) DO UPDATE
		 SET value = $2, updated_by = $3, updated_at = NOW()`,
		key, value, updatedBy); err != nil {
		return fmt.Errorf("upserting setting %s: %w", key, err)
	}
	if err := notifySetting(ctx, tx, key); err != nil {
		return fmt.Errorf("upserting setting %s: %w", key, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("upserting setting %s: %w", key, err)
	}
	return nil
}

// notifySetting announces key on SettingsChannel when tx commits.
func notifySetting(ctx context.Context, tx pgx.Tx, key string) error {
	_, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, SettingsChannel, key)
	return err
}

// Swap stores value at key only while the stored value is still old (nil:
// none stored), and deletes the keys in drop in the same transaction:
// false, with nothing written, when another write came between.
func (r *SettingsRepository) Swap(ctx context.Context, key string, old, value json.RawMessage, updatedBy uuid.UUID, drop ...string) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("swapping setting %s: %w", key, err)
	}
	defer tx.Rollback(ctx)

	var tag pgconn.CommandTag
	if old == nil {
		tag, err = tx.Exec(ctx,
			`INSERT INTO system_settings (key, value, updated_by, updated_at)
			 VALUES ($1, $2, $3, NOW())
			 ON CONFLICT (key) DO NOTHING`,
			key, value, updatedBy)
	} else {
		tag, err = tx.Exec(ctx,
			`UPDATE system_settings SET value = $2, updated_by = $3, updated_at = NOW()
			 WHERE key = $1 AND value = $4::jsonb`,
			key, value, updatedBy, old)
	}
	if err != nil {
		return false, fmt.Errorf("swapping setting %s: %w", key, err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if len(drop) > 0 {
		if _, err := tx.Exec(ctx, "DELETE FROM system_settings WHERE key = ANY($1)", drop); err != nil {
			return false, fmt.Errorf("swapping setting %s: %w", key, err)
		}
	}
	if err := notifySetting(ctx, tx, key); err != nil {
		return false, fmt.Errorf("swapping setting %s: %w", key, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("swapping setting %s: %w", key, err)
	}
	return true, nil
}
