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
	// The revision it reports it serves on its current stream: nil until
	// it reports (a data plane from before the report never does).
	// LastRevision is only what was sent.
	AppliedRevision *int64     `json:"applied_revision"`
	AppliedAt       *time.Time `json:"applied_at"`
	// The last revision it refused (0: none since it last served one), and why.
	RefusedRevision int64  `json:"refused_revision"`
	ApplyError      string `json:"apply_error"`
	// What of the revision it serves it could not build, one line each:
	// those resources answer 503 or are left out, the rest is served.
	ApplyErrors []string `json:"apply_errors"`
	// The GeoIP database it reports it uses (zero: none, or not told).
	Geoip GeoipInUse `json:"geoip"`
}

// GeoipInUse is the GeoIP database a data plane uses: its metadata's type
// and build time, and the file's SHA-256.
type GeoipInUse struct {
	Type       string `json:"type"`
	BuildEpoch int64  `json:"build_epoch"`
	SHA256     string `json:"sha256"`
}

// Applied is what a data plane reports it serves.
type Applied struct {
	Serving, Refused int64
	Error            string
	// What of the revision served could not be built.
	Errors []string
	Geoip  GeoipInUse
}

// Contact is what a data plane told on its last contact.
type Contact struct {
	// The stream it came on: one id per Watch.
	Stream                               string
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
	d.created_at, d.revoked_at, d.last_seen_at, d.last_revision, d.last_addr, d.version, d.hostname, d.stream_ports,
	d.applied_revision, d.applied_at, d.refused_revision, d.apply_error, d.apply_errors,
	d.geoip_type, d.geoip_build_epoch, d.geoip_sha256`

func scanDataPlane(row pgx.Row) (*DataPlane, error) {
	var d DataPlane
	err := row.Scan(&d.ID, &d.EnvironmentID, &d.EnvironmentSlug, &d.Name, &d.CertSerial,
		&d.CertExpiresAt, &d.CreatedAt, &d.RevokedAt, &d.LastSeenAt, &d.LastRevision,
		&d.LastAddr, &d.Version, &d.Hostname, &d.StreamPorts,
		&d.AppliedRevision, &d.AppliedAt, &d.RefusedRevision, &d.ApplyError, &d.ApplyErrors,
		&d.Geoip.Type, &d.Geoip.BuildEpoch, &d.Geoip.SHA256)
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

// InactiveSerials is, of serials, those with no active certificate:
// revoked, or not known (gone with their environment). One query.
func (r *DataPlaneRepository) InactiveSerials(ctx context.Context, serials []string) ([]string, error) {
	if len(serials) == 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT s FROM unnest($1::text[]) AS s
		WHERE NOT EXISTS (SELECT 1 FROM data_planes WHERE cert_serial = s AND revoked_at IS NULL)`, serials)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Seen records a contact on the data plane's current stream: the revision
// sent, the peer address and what the data plane reported about itself. A
// contact on an older stream, not yet gone, is ignored.
func (r *DataPlaneRepository) Seen(ctx context.Context, id uuid.UUID, c Contact) error {
	_, err := r.pool.Exec(ctx, `UPDATE data_planes SET last_seen_at = NOW(), last_revision = $2,
		last_addr = $3, version = $4, hostname = $5, stream_ports = $6
		WHERE id = $1 AND stream_id = $7`,
		id, c.Revision, c.Addr, c.Version, c.Hostname, c.StreamPorts, c.Stream)
	return err
}

// Opened records the start of a stream, which becomes the data plane's
// current one: its contacts and the reports from its connection count,
// and nothing is confirmed yet.
func (r *DataPlaneRepository) Opened(ctx context.Context, id uuid.UUID, c Contact) error {
	_, err := r.pool.Exec(ctx, `UPDATE data_planes SET last_seen_at = NOW(), last_revision = $2,
		last_addr = $3, version = $4, hostname = $5, stream_ports = $6, stream_addr = $3, stream_id = $7,
		applied_revision = NULL, applied_at = NULL, refused_revision = 0, apply_error = '', apply_errors = '{}'
		WHERE id = $1`,
		id, c.Revision, c.Addr, c.Version, c.Hostname, c.StreamPorts, c.Stream)
	return err
}

// Applied records what a data plane reports it serves, if the report came
// from the connection of its current stream (addr); returns whether it did.
func (r *DataPlaneRepository) Applied(ctx context.Context, id uuid.UUID, addr string, a Applied) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE data_planes SET applied_revision = $3, applied_at = NOW(),
		refused_revision = $4, apply_error = $5, apply_errors = $6,
		geoip_type = $7, geoip_build_epoch = $8, geoip_sha256 = $9 WHERE id = $1 AND stream_addr = $2`,
		id, addr, a.Serving, a.Refused, a.Error, nonNil(a.Errors), a.Geoip.Type, a.Geoip.BuildEpoch, a.Geoip.SHA256)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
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

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// HealthChecker is one health checker of a data plane: the nodes of an
// upstream (route, service) and how it finds them.
type HealthChecker struct {
	// upstreams/u1, routes/r1...
	Owner string       `json:"owner"`
	Type  string       `json:"type"`
	Nodes []HealthNode `json:"nodes"`
}

// HealthNode is a checked node: healthy, unhealthy, mostly_healthy or
// mostly_unhealthy, and the counts toward its next change.
type HealthNode struct {
	Host           string `json:"host"`
	Port           int    `json:"port"`
	Status         string `json:"status"`
	Success        int    `json:"success"`
	HTTPFailure    int    `json:"http_failure"`
	TCPFailure     int    `json:"tcp_failure"`
	TimeoutFailure int    `json:"timeout_failure"`
}

// DataPlaneHealth is a data plane's last health report.
type DataPlaneHealth struct {
	Name       string
	ReportedAt time.Time
	Checkers   []HealthChecker
}

// RecordHealth replaces the data plane's health report.
func (r *DataPlaneRepository) RecordHealth(ctx context.Context, id uuid.UUID, checkers []HealthChecker) error {
	if checkers == nil {
		checkers = []HealthChecker{}
	}
	_, err := r.pool.Exec(ctx, `UPDATE data_planes SET upstream_health = $2, health_reported_at = NOW()
		WHERE id = $1`, id, checkers)
	return err
}

// Health lists the last health report of each unrevoked data plane of env
// that reported, by name.
func (r *DataPlaneRepository) Health(ctx context.Context, env uuid.UUID) ([]DataPlaneHealth, error) {
	rows, err := r.pool.Query(ctx, `SELECT name, health_reported_at, upstream_health FROM data_planes
		WHERE environment_id = $1 AND revoked_at IS NULL AND health_reported_at IS NOT NULL
		ORDER BY name`, env)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DataPlaneHealth{}
	for rows.Next() {
		var h DataPlaneHealth
		if err := rows.Scan(&h.Name, &h.ReportedAt, &h.Checkers); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
