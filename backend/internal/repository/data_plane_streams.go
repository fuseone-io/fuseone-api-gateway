// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The configuration a stream gets: with the consumers bound to a service
// (its data plane enforces the binding), or without them.
const (
	FormEnforcing = "enforcing"
	FormLegacy    = "legacy"
)

var (
	// ErrStreamRefused: the data plane is revoked, or not of the
	// environment its stream was opened for.
	ErrStreamRefused = errors.New("data plane stream refused")
	// ErrInstanceGone: the control plane instance is stopped, past its TTL
	// or unknown to the registry.
	ErrInstanceGone = errors.New("control plane instance not live")
	// ErrStreamGone: the stream is closed, past its TTL, of another
	// instance or data plane, or unknown.
	ErrStreamGone = errors.New("data plane stream not open")
	// ErrUnsentRevision: a report cannot anticipate a later send.
	ErrUnsentRevision = errors.New("revision not sent on this stream")
)

// The presence a stream or an instance keeps, renewed every 30 s: past
// StreamTTL without one it counts no more. Closed streams and gone
// instances are kept StreamRetention, then removed.
const (
	StreamTTL       = 90 * time.Second
	StreamRetention = 24 * time.Hour
)

// StreamRepository records the control plane instances running and the
// Watch streams each serves, besides each data plane's current stream in
// data_planes.
type StreamRepository struct {
	pool *pgxpool.Pool
	// TTL and Retention as above; Batch: the most rows a sweep step takes.
	TTL, Retention time.Duration
	Batch          int
}

func NewStreamRepository(pool *pgxpool.Pool) *StreamRepository {
	return &StreamRepository{pool: pool, TTL: StreamTTL, Retention: StreamRetention, Batch: 1000}
}

func (r *StreamRepository) ttl() float64 { return r.TTL.Seconds() }

// liveInstance is the condition on control_plane_instances i of a live
// instance, the TTL being $ttl.
const liveInstance = `i.stopped_at IS NULL AND i.seen_at >= NOW() - make_interval(secs => @ttl)`

// ControlPlaneInstance is a running control plane process.
type ControlPlaneInstance struct {
	ID                uuid.UUID
	Hostname, Version string
	Capabilities      []string
}

// RegisterInstance records a starting instance: live from now.
func (r *StreamRepository) RegisterInstance(ctx context.Context, i ControlPlaneInstance) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO control_plane_instances (instance_id, hostname, version, capabilities)
		VALUES ($1, $2, $3, $4)`, i.ID, i.Hostname, i.Version, nonNil(i.Capabilities))
	return err
}

// Beat renews a live instance and those of streams that are still its own,
// open and live; returns whether the instance was, and the streams that
// were not. Nothing past its TTL or closed comes back by it.
func (r *StreamRepository) Beat(ctx context.Context, instance uuid.UUID, streams []uuid.UUID) (bool, []uuid.UUID, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	args := pgx.NamedArgs{"instance": instance, "ttl": r.ttl(), "streams": streams}
	tag, err := tx.Exec(ctx, `UPDATE control_plane_instances i SET seen_at = NOW()
		WHERE i.instance_id = @instance AND `+liveInstance, args)
	if err != nil {
		return false, nil, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil, nil
	}
	rows, err := tx.Query(ctx, `UPDATE data_plane_streams SET seen_at = NOW()
		WHERE stream_id = ANY(@streams) AND instance_id = @instance AND closed_at IS NULL
		AND seen_at >= NOW() - make_interval(secs => @ttl) RETURNING stream_id`, args)
	if err != nil {
		return false, nil, err
	}
	renewed, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return false, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, nil, err
	}
	active := make(map[uuid.UUID]struct{}, len(renewed))
	for _, id := range renewed {
		active[id] = struct{}{}
	}
	var lost []uuid.UUID
	for _, id := range streams {
		if _, ok := active[id]; !ok {
			lost = append(lost, id)
		}
	}
	return true, lost, nil
}

// StopInstance closes the instance's streams and marks it stopped.
func (r *StreamRepository) StopInstance(ctx context.Context, instance uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if _, err := tx.Exec(ctx, `UPDATE data_plane_streams SET closed_at = NOW()
		WHERE instance_id = $1 AND closed_at IS NULL`, instance); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE control_plane_instances SET stopped_at = COALESCE(stopped_at, NOW())
		WHERE instance_id = $1`, instance); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// StreamOpen is a stream as its instance opens it: the capabilities the
// data plane announced (as kept) and the form chosen from them.
type StreamOpen struct {
	ID, Instance uuid.UUID
	Capabilities []string
	Form         string
}

// Open makes the stream the data plane's current one (as Opened does)
// and records it, together or not at all: ErrStreamRefused when the data
// plane is revoked or not of env, ErrInstanceGone when the instance is
// not live.
func (r *StreamRepository) Open(ctx context.Context, dp, env uuid.UUID, c Contact, s StreamOpen) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	tag, err := tx.Exec(ctx, `UPDATE data_planes SET last_seen_at = NOW(), last_revision = $2,
		last_addr = $3, version = $4, hostname = $5, stream_ports = $6, stream_addr = $3, stream_id = $7,
		applied_revision = NULL, applied_at = NULL, refused_revision = 0, apply_error = '', apply_errors = '{}'
		WHERE id = $1 AND environment_id = $8 AND revoked_at IS NULL`,
		dp, c.Revision, c.Addr, c.Version, c.Hostname, c.StreamPorts, c.Stream, env)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrStreamRefused
	}
	tag, err = tx.Exec(ctx, `INSERT INTO data_plane_streams (stream_id, data_plane_id, environment_id, instance_id,
			peer_addr, version, capabilities, form)
		SELECT @id, @dp, @env, i.instance_id, @addr, @version, @capabilities, @form
		FROM control_plane_instances i WHERE i.instance_id = @instance AND `+liveInstance,
		pgx.NamedArgs{"id": s.ID, "dp": dp, "env": env, "instance": s.Instance, "addr": c.Addr,
			"version": c.Version, "capabilities": nonNil(s.Capabilities), "form": s.Form, "ttl": r.ttl()})
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrInstanceGone
	}
	return tx.Commit(ctx)
}

// openStream is the condition on data_plane_streams s of an open, live
// stream of a live instance.
const openStream = `s.closed_at IS NULL AND s.seen_at >= NOW() - make_interval(secs => @ttl)
	AND EXISTS (SELECT 1 FROM control_plane_instances i WHERE i.instance_id = s.instance_id AND ` + liveInstance + `)`

// Sent records the revision a stream was sent. A wait for confirmation
// begins at the first send after a confirmed one; sends while one is
// awaited do not renew it. ErrStreamGone when the stream is not open.
func (r *StreamRepository) Sent(ctx context.Context, stream uuid.UUID, revision int64) error {
	tag, err := r.pool.Exec(ctx, `UPDATE data_plane_streams s SET sent_revision = @revision::bigint, sent_at = NOW(),
		progress_at = CASE WHEN s.sent_revision > 0 AND s.reported_with_id
			AND s.applied_revision = s.sent_revision AND s.refused_revision < s.sent_revision
			AND s.sent_revision <> @revision::bigint THEN NOW() ELSE s.progress_at END
		WHERE s.stream_id = @stream AND `+openStream,
		pgx.NamedArgs{"stream": stream, "revision": revision, "ttl": r.ttl()})
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrStreamGone
	}
	return nil
}

// Close closes a stream.
func (r *StreamRepository) Close(ctx context.Context, stream uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `UPDATE data_plane_streams SET closed_at = NOW()
		WHERE stream_id = $1 AND closed_at IS NULL`, stream)
	return err
}

// StreamReport is what a data plane reports it serves on a stream:
// WithID when the report named the stream, otherwise the stream its
// instance associates with the report's connection (Addr).
type StreamReport struct {
	Stream, DataPlane, Environment, Instance uuid.UUID
	Addr                                     string
	WithID                                   bool
	Applied                                  Applied
	// Lease is the configuration revision of the lease this report
	// confirms serving (a plans stream's clean report of what it was
	// sent with one); 0: none.
	Lease int64
}

// Report records a report on its stream, and on the data plane's record
// too while that stream is its current one; returns whether it is.
// ErrStreamGone when the stream is not the open stream of that data
// plane, environment and instance. A report without the stream's id is
// taken only on the current stream from the current address (false:
// nothing written), and never confirms a revision. A report older than
// one taken changes nothing. Only a named report of the revision sent
// can withdraw a refusal with the same serving revision.
func (r *StreamRepository) Report(ctx context.Context, rep StreamReport) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	args := pgx.NamedArgs{"stream": rep.Stream, "dp": rep.DataPlane, "env": rep.Environment,
		"instance": rep.Instance, "addr": rep.Addr, "ttl": r.ttl(), "with_id": rep.WithID,
		"serving": rep.Applied.Serving, "refused": rep.Applied.Refused, "lease": rep.Lease,
		"cache_unsafe": cacheUnsafe(rep.Applied.Errors)}
	var sent, applied *int64
	var refused int64
	var current bool
	err = tx.QueryRow(ctx, `SELECT s.sent_revision, s.applied_revision, s.refused_revision,
			EXISTS (SELECT 1 FROM data_planes d WHERE d.id = s.data_plane_id AND d.stream_id = @stream::uuid::text
				AND (@with_id::boolean OR d.stream_addr = @addr))
		FROM data_plane_streams s
		WHERE s.stream_id = @stream AND s.data_plane_id = @dp AND s.environment_id = @env
			AND s.instance_id = @instance AND `+openStream+`
		FOR UPDATE OF s`, args).Scan(&sent, &applied, &refused, &current)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrStreamGone
	}
	if err != nil {
		return false, err
	}
	if !rep.WithID && !current {
		return false, nil
	}
	a := rep.Applied
	// On the RPC path the turn guarantees that Sent has completed.
	// Never let an earlier report confirm a later send. If a gateway
	// refused this snapshot and kept a newer cache, keep the refusal
	// here and the actual serving revision in the compatibility record.
	if sent != nil && (a.Serving > *sent || a.Refused > *sent) {
		if a.Refused == 0 || a.Refused != *sent {
			return false, ErrUnsentRevision
		}
		args["serving"] = nil
	}
	if applied != nil && a.Serving < *applied {
		return current, nil // late
	}
	if a.Refused < refused && (a.Serving < refused || eq(applied, a.Serving)) {
		withdrawn := rep.WithID && a.Refused == 0 && a.Serving == refused && eq(sent, refused)
		if !withdrawn {
			return current, nil // late or unconfirmed
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE data_plane_streams s SET applied_revision = @serving::bigint,
			refused_revision = @refused::bigint, reported_at = NOW(), reported_with_id = @with_id::boolean,
			confirmed_lease_revision = NULLIF(@lease::bigint, 0), cache_unsafe = @cache_unsafe::boolean,
			progress_at = CASE WHEN @with_id::boolean AND s.sent_revision > 0 AND s.sent_revision = @serving::bigint
				AND (@refused::bigint = 0 OR @refused::bigint < @serving::bigint)
				THEN NOW() ELSE s.progress_at END
		WHERE s.stream_id = @stream`, args); err != nil {
		return false, err
	}
	if current {
		if _, err := tx.Exec(ctx, `UPDATE data_planes SET applied_revision = $3, applied_at = NOW(),
			refused_revision = $4, apply_error = $5, apply_errors = $6,
			geoip_type = $7, geoip_build_epoch = $8, geoip_sha256 = $9
			WHERE id = $1 AND stream_id = $2`,
			rep.DataPlane, rep.Stream.String(), a.Serving, a.Refused, a.Error, nonNil(a.Errors),
			a.Geoip.Type, a.Geoip.BuildEpoch, a.Geoip.SHA256); err != nil {
			return false, err
		}
	}
	return current, tx.Commit(ctx)
}

// Sweep closes open streams past their TTL, then removes the streams
// closed and the instances gone longer than Retention, at most Batch rows
// a step, skipping the rows another sweep holds; an instance still named
// by a stream stays. Returns the rows removed.
func (r *StreamRepository) Sweep(ctx context.Context) (int, error) {
	args := pgx.NamedArgs{"ttl": r.ttl(), "keep": r.Retention.Seconds(), "batch": r.Batch}
	if _, err := r.pool.Exec(ctx, `UPDATE data_plane_streams SET closed_at = NOW()
		WHERE stream_id IN (SELECT stream_id FROM data_plane_streams
			WHERE closed_at IS NULL AND seen_at < NOW() - make_interval(secs => @ttl)
			LIMIT @batch FOR UPDATE SKIP LOCKED)
		AND closed_at IS NULL AND seen_at < NOW() - make_interval(secs => @ttl)`, args); err != nil {
		return 0, err
	}
	streams, err := r.pool.Exec(ctx, `DELETE FROM data_plane_streams
		WHERE stream_id IN (SELECT stream_id FROM data_plane_streams
			WHERE closed_at < NOW() - make_interval(secs => @keep)
			LIMIT @batch FOR UPDATE SKIP LOCKED)
		AND closed_at < NOW() - make_interval(secs => @keep)`, args)
	if err != nil {
		return 0, err
	}
	instances, err := r.pool.Exec(ctx, `DELETE FROM control_plane_instances i
		WHERE i.instance_id IN (SELECT instance_id FROM control_plane_instances
			WHERE COALESCE(stopped_at, seen_at) < NOW() - make_interval(secs => @keep)
			LIMIT @batch FOR UPDATE SKIP LOCKED)
		AND COALESCE(i.stopped_at, i.seen_at) < NOW() - make_interval(secs => @keep)
		AND NOT EXISTS (SELECT 1 FROM data_plane_streams s WHERE s.instance_id = i.instance_id)`, args)
	if err != nil {
		return 0, err
	}
	return int(streams.RowsAffected() + instances.RowsAffected()), nil
}

// Capabilities reads what the console shows of env's data planes, all of
// it at one instant of the database.
func (r *StreamRepository) Capabilities(ctx context.Context, env uuid.UUID) (*CapabilityView, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only
	in := capInput{TTL: r.TTL, Required: []string{CapabilityBindingFilter}, Undeclared: map[uuid.UUID]bool{}}
	args := pgx.NamedArgs{"env": env, "ttl": r.ttl()}
	// NOW() is the transaction's start: one instant for all that follows.
	err = tx.QueryRow(ctx, `SELECT NOW(), COALESCE(r.revision, 0), COALESCE(r.updated_at, 'epoch')
		FROM (SELECT 1) one LEFT JOIN gateway_config_revisions r ON r.environment_id = @env`, args).
		Scan(&in.Now, &in.Revision, &in.RevisionAt)
	if err != nil {
		return nil, err
	}
	// A current stream fresh in data_planes that no instance recorded: a
	// control plane that records none serves it.
	rows, err := tx.Query(ctx, `SELECT d.id, d.name, d.cert_expires_at,
			d.last_seen_at >= NOW() - make_interval(secs => @ttl) AND d.stream_id <> ''
			AND NOT EXISTS (SELECT 1 FROM data_plane_streams s WHERE s.data_plane_id = d.id AND s.stream_id::text = d.stream_id)
		FROM data_planes d WHERE d.environment_id = @env AND d.revoked_at IS NULL ORDER BY d.name`, args)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var d capDataPlane
		var undeclared *bool
		if err := rows.Scan(&d.ID, &d.Name, &d.CertExpiresAt, &undeclared); err != nil {
			rows.Close()
			return nil, err
		}
		if undeclared != nil && *undeclared {
			in.Undeclared[d.ID] = true
		}
		in.DataPlanes = append(in.DataPlanes, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = tx.Query(ctx, `SELECT s.data_plane_id, s.form, s.capabilities, s.version, s.sent_revision,
			s.applied_revision, s.refused_revision, s.reported_at, s.reported_with_id, s.opened_at, s.seen_at,
			s.progress_at, i.seen_at, i.hostname, i.capabilities, `+liveInstance+`, s.cache_unsafe
		FROM data_plane_streams s JOIN control_plane_instances i ON i.instance_id = s.instance_id
		WHERE s.environment_id = @env AND s.closed_at IS NULL ORDER BY s.opened_at, s.stream_id`, args)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var s capStream
		if err := rows.Scan(&s.DataPlane, &s.Form, &s.Capabilities, &s.Version, &s.SentRevision,
			&s.AppliedRevision, &s.RefusedRevision, &s.ReportedAt, &s.ReportedWithID, &s.OpenedAt, &s.SeenAt,
			&s.ProgressAt, &s.InstanceSeenAt, &s.InstanceHost, &s.InstanceCaps, &s.InstanceLive, &s.CacheUnsafe); err != nil {
			rows.Close()
			return nil, err
		}
		in.Streams = append(in.Streams, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	v := classifyCapabilities(in)
	return &v, nil
}
