// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// GeoipSettings is how the control plane gets the GeoIP database it
// streams to data planes: which MaxMind edition, with which account.
type GeoipSettings struct {
	Enabled   bool   `json:"enabled"`
	Edition   string `json:"edition"`
	AccountID string `json:"account_id"`
	// Sealed with GATEWAY_CONFIG_KEY; never sent to the console.
	LicenseKey   string     `json:"-"`
	RefreshHours int        `json:"refresh_hours"`
	LastCheckAt  *time.Time `json:"last_check_at"`
	// Why the last check failed; empty when it did not.
	LastError string    `json:"last_error"`
	UpdatedAt time.Time `json:"updated_at"`
}

// GeoipDatabase is the database in use, without its data.
type GeoipDatabase struct {
	Edition string `json:"edition"`
	// MaxMind's release (20261222).
	Version   string    `json:"version"`
	SHA256    string    `json:"sha256"`
	Size      int64     `json:"size"`
	FetchedAt time.Time `json:"fetched_at"`
}

type GeoipRepository struct {
	pool *pgxpool.Pool
}

func NewGeoipRepository(pool *pgxpool.Pool) *GeoipRepository {
	return &GeoipRepository{pool: pool}
}

func (r *GeoipRepository) Settings(ctx context.Context) (GeoipSettings, error) {
	var s GeoipSettings
	err := r.pool.QueryRow(ctx, `SELECT enabled, edition, account_id, license_key, refresh_hours,
		last_check_at, last_error, updated_at FROM geoip_settings`).Scan(&s.Enabled, &s.Edition, &s.AccountID,
		&s.LicenseKey, &s.RefreshHours, &s.LastCheckAt, &s.LastError, &s.UpdatedAt)
	return s, err
}

// SaveSettings stores s; its LicenseKey only with withKey.
func (r *GeoipRepository) SaveSettings(ctx context.Context, s GeoipSettings, withKey bool) error {
	_, err := r.pool.Exec(ctx, `UPDATE geoip_settings SET enabled = $1, edition = $2, account_id = $3,
		refresh_hours = $4, license_key = CASE WHEN $5 THEN $6 ELSE license_key END, updated_at = NOW()`,
		s.Enabled, s.Edition, s.AccountID, s.RefreshHours, withKey, s.LicenseKey)
	return err
}

// Claim takes the next check: true when downloads are enabled and none was
// made within refresh_hours (or force), so that one replica checks.
func (r *GeoipRepository) Claim(ctx context.Context, force bool) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE geoip_settings SET last_check_at = NOW()
		WHERE enabled AND ($1 OR last_check_at IS NULL
			OR last_check_at < NOW() - make_interval(hours => refresh_hours))`, force)
	return tag.RowsAffected() == 1, err
}

// RecordCheck records how the claimed check went: why it failed, or "".
func (r *GeoipRepository) RecordCheck(ctx context.Context, failure string) error {
	_, err := r.pool.Exec(ctx, `UPDATE geoip_settings SET last_error = $1`, failure)
	return err
}

// Current is the database in use, nil if none.
func (r *GeoipRepository) Current(ctx context.Context) (*GeoipDatabase, error) {
	var d GeoipDatabase
	err := r.pool.QueryRow(ctx, `SELECT edition, version, sha256, size, fetched_at FROM geoip_database`).
		Scan(&d.Edition, &d.Version, &d.SHA256, &d.Size, &d.FetchedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// Data is the file of the database in use if its SHA-256 is sha, else nil.
func (r *GeoipRepository) Data(ctx context.Context, sha string) ([]byte, error) {
	var data []byte
	err := r.pool.QueryRow(ctx, `SELECT data FROM geoip_database WHERE sha256 = $1`, sha).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return data, err
}

// Store makes data the database in use.
func (r *GeoipRepository) Store(ctx context.Context, d GeoipDatabase, data []byte) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO geoip_database (id, edition, version, sha256, size, data)
		VALUES (TRUE, $1, $2, $3, $4, $5)
		ON CONFLICT (id) DO UPDATE SET edition = $1, version = $2, sha256 = $3, size = $4, data = $5,
			fetched_at = NOW()`, d.Edition, d.Version, d.SHA256, int64(len(data)), data)
	return err
}
