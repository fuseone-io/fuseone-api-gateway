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

// DataPlane is a fuseone-gw data plane known by its client certificate.
type DataPlane struct {
	ID              uuid.UUID  `json:"id"`
	EnvironmentID   uuid.UUID  `json:"environment_id"`
	EnvironmentSlug string     `json:"environment"`
	Name            string     `json:"name"`
	CertSerial      string     `json:"cert_serial"`
	CertExpiresAt   time.Time  `json:"cert_expires_at"`
	CreatedAt       time.Time  `json:"created_at"`
	RevokedAt       *time.Time `json:"revoked_at"`
	LastSeenAt      *time.Time `json:"last_seen_at"`
	LastRevision    int64      `json:"last_revision"`
	LastAddr        string     `json:"last_addr"`
	Version         string     `json:"version"`
	Hostname        string     `json:"hostname"`
	// The ports it may open for stream routes (its --stream-ports).
	StreamPorts string `json:"stream_ports"`
}

// Contact is what a data plane told on its last contact.
type Contact struct {
	Revision                             int64
	Addr, Version, Hostname, StreamPorts string
}

// RevokedChannel announces each revoked certificate serial, so a running
// control plane ends that data plane's stream at once.
const RevokedChannel = "data_plane_revoked"

type DataPlaneRepository struct {
	pool *pgxpool.Pool
}

func NewDataPlaneRepository(pool *pgxpool.Pool) *DataPlaneRepository {
	return &DataPlaneRepository{pool: pool}
}

const dataPlaneColumns = `d.id, d.environment_id, e.slug, d.name, d.cert_serial, d.cert_expires_at,
	d.created_at, d.revoked_at, d.last_seen_at, d.last_revision, d.last_addr, d.version, d.hostname, d.stream_ports`

func scanDataPlane(row pgx.Row) (*DataPlane, error) {
	var d DataPlane
	err := row.Scan(&d.ID, &d.EnvironmentID, &d.EnvironmentSlug, &d.Name, &d.CertSerial,
		&d.CertExpiresAt, &d.CreatedAt, &d.RevokedAt, &d.LastSeenAt, &d.LastRevision,
		&d.LastAddr, &d.Version, &d.Hostname, &d.StreamPorts)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// Register records a certificate issued to data plane `name` of `env`.
// Fails while another certificate of that name is active in the environment.
func (r *DataPlaneRepository) Register(ctx context.Context, env uuid.UUID, name, serial string, expires time.Time) (*DataPlane, error) {
	var id uuid.UUID
	err := r.pool.QueryRow(ctx, `INSERT INTO data_planes (environment_id, name, cert_serial, cert_expires_at)
		VALUES ($1, $2, $3, $4) RETURNING id`, env, name, serial, expires).Scan(&id)
	if err != nil {
		return nil, err
	}
	return scanDataPlane(r.pool.QueryRow(ctx, `SELECT `+dataPlaneColumns+`
		FROM data_planes d JOIN environments e ON e.id = d.environment_id WHERE d.id = $1`, id))
}

// BySerial finds the data plane of a certificate serial (nil if none).
func (r *DataPlaneRepository) BySerial(ctx context.Context, serial string) (*DataPlane, error) {
	d, err := scanDataPlane(r.pool.QueryRow(ctx, `SELECT `+dataPlaneColumns+`
		FROM data_planes d JOIN environments e ON e.id = d.environment_id
		WHERE d.cert_serial = $1`, serial))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return d, err
}

// Revoke revokes the active certificates of data plane `name` of `env`;
// returns their serials.
func (r *DataPlaneRepository) Revoke(ctx context.Context, env uuid.UUID, name string) ([]string, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	rows, err := tx.Query(ctx, `UPDATE data_planes SET revoked_at = NOW()
		WHERE environment_id = $1 AND name = $2 AND revoked_at IS NULL RETURNING cert_serial`, env, name)
	if err != nil {
		return nil, err
	}
	serials, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	for _, serial := range serials {
		if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, RevokedChannel, serial); err != nil {
			return nil, err
		}
	}
	return serials, tx.Commit(ctx)
}

// Seen records a contact: the revision sent, the peer address and what the
// data plane reported about itself.
func (r *DataPlaneRepository) Seen(ctx context.Context, id uuid.UUID, c Contact) error {
	_, err := r.pool.Exec(ctx, `UPDATE data_planes SET last_seen_at = NOW(), last_revision = $2,
		last_addr = $3, version = $4, hostname = $5, stream_ports = $6 WHERE id = $1`,
		id, c.Revision, c.Addr, c.Version, c.Hostname, c.StreamPorts)
	return err
}

// List lists an environment's data planes, newest first.
func (r *DataPlaneRepository) List(ctx context.Context, env uuid.UUID) ([]DataPlane, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+dataPlaneColumns+`
		FROM data_planes d JOIN environments e ON e.id = d.environment_id
		WHERE d.environment_id = $1 ORDER BY d.created_at DESC`, env)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DataPlane
	for rows.Next() {
		d, err := scanDataPlane(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}
