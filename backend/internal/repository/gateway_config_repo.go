// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ConfigKinds are the gateway resources kept in Postgres and streamed to the
// data planes, named as the APISIX Admin API names them.
var ConfigKinds = []string{
	"routes", "services", "upstreams", "consumers", "plugin_configs",
	"global_rules", "consumer_groups", "ssls", "plugin_metadata", "secrets",
	"protos", "stream_routes",
}

// GatewayOnlyKinds are resources only fuseone-gw has: kept in Postgres
// alone, never in APISIX, and left alone by an import from APISIX.
var GatewayOnlyKinds = []string{"platform_flows", "waf_profiles", "lists"}

// allKinds are the kinds a snapshot carries.
func allKinds() []string { return append(slices.Clone(ConfigKinds), GatewayOnlyKinds...) }

// ConfigChannel is the LISTEN/NOTIFY channel announcing a changed
// environment (payload: its id).
const ConfigChannel = "gateway_config"

// ConfigSnapshot is an environment's whole gateway configuration at a
// revision: a JSON object with one list per kind.
type ConfigSnapshot struct {
	Revision int64
	JSON     json.RawMessage
}

// GatewayConfigRepository keeps the gateway configuration of each
// environment, versioned by a per-environment revision.
type GatewayConfigRepository struct {
	pool  *pgxpool.Pool
	guard ChangeGuard
}

// ChangeGuard checks, in the transaction of a change made outside a
// publication, the environment as it would commit; an error cancels it.
type ChangeGuard func(ctx context.Context, tx pgx.Tx, env uuid.UUID) error

// SetChangeGuard has every change outside a publication checked by g.
func (r *GatewayConfigRepository) SetChangeGuard(g ChangeGuard) { r.guard = g }

func NewGatewayConfigRepository(pool *pgxpool.Pool) *GatewayConfigRepository {
	return &GatewayConfigRepository{pool: pool}
}

func checkKind(kind string) error {
	if !slices.Contains(allKinds(), kind) {
		return fmt.Errorf("unknown gateway resource kind %q", kind)
	}
	return nil
}

// change runs fn in a transaction holding the environment's revision row,
// with the revision a change would get. fn reports whether it changed
// anything: if so the revision is bumped and announced, otherwise the
// transaction is rolled back. Returns the environment's revision.
func (r *GatewayConfigRepository) change(ctx context.Context, env uuid.UUID,
	fn func(tx pgx.Tx, next int64) (bool, error)) (int64, error) {
	// Inside a publication, the change is part of it: on a transaction of
	// its own it would wait for the revision lock the publication holds.
	if p := currentPublication(ctx, r.pool, env); p != nil {
		changed, err := fn(p.tx, p.next)
		if err != nil {
			return 0, err
		}
		p.changed = p.changed || changed
		return p.next, nil
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit

	if r.guard != nil {
		// The writer that checks the adhered APIs, for this transaction
		// (000074): an earlier binary, which does not, is fenced off where
		// an API adhered.
		if _, err := tx.Exec(ctx, `SELECT set_config('fuseone.gateway_writer', 'checked', true)`); err != nil {
			return 0, err
		}
		inner := fn
		fn = func(tx pgx.Tx, next int64) (bool, error) {
			changed, err := inner(tx, next)
			if err != nil || !changed {
				return changed, err
			}
			return true, r.guard(ctx, tx, env)
		}
	}
	return changeAndCommit(ctx, tx, env, fn)
}

// changeAndCommit takes the revision lock and commits only if fn makes a
// change. The caller defers rollback for failures and unchanged resources.
func changeAndCommit(ctx context.Context, tx pgx.Tx, env uuid.UUID,
	fn func(tx pgx.Tx, next int64) (bool, error)) (int64, error) {
	// Lock the parent before the revision. ON CONFLICT alone skips the FK
	// check for an existing revision, so a concurrent environment deletion
	// could hold the parent while waiting for our revision to cascade.
	if _, err := tx.Exec(ctx, `INSERT INTO gateway_config_revisions (environment_id)
		SELECT id FROM environments WHERE id = $1 FOR KEY SHARE
		ON CONFLICT DO NOTHING`, env); err != nil {
		return 0, err
	}
	var current int64
	if err := tx.QueryRow(ctx, `SELECT revision FROM gateway_config_revisions
		WHERE environment_id = $1 FOR UPDATE`, env).Scan(&current); errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("%w: %s", ErrEnvironmentNotFound, env)
	} else if err != nil {
		return 0, err
	}
	changed, err := fn(tx, current+1)
	if err != nil {
		return 0, err
	}
	if !changed {
		return current, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE gateway_config_revisions SET revision = $2, updated_at = NOW()
		WHERE environment_id = $1`, env, current+1); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, ConfigChannel, env.String()); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return current + 1, nil
}

const upsertResource = `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
	VALUES ($1, $2, $3, $4, $5)
	ON CONFLICT (environment_id, kind, resource_id) DO UPDATE
	SET value = EXCLUDED.value, revision = EXCLUDED.revision, updated_at = NOW()
	WHERE gateway_resources.value IS DISTINCT FROM EXCLUDED.value`

// Put stores a resource; the revision moves only if its value changed.
func (r *GatewayConfigRepository) Put(ctx context.Context, env uuid.UUID, kind, id string, value json.RawMessage) (int64, error) {
	if err := checkKind(kind); err != nil {
		return 0, err
	}
	return r.change(ctx, env, func(tx pgx.Tx, next int64) (bool, error) {
		tag, err := tx.Exec(ctx, upsertResource, env, kind, id, value, next)
		return tag.RowsAffected() > 0, err
	})
}

// ErrExists: Insert found a resource with that id.
var ErrExists = errors.New("a resource with this id exists")

// Insert stores a new resource; ErrExists if the id is in use, and the
// revision does not move.
func (r *GatewayConfigRepository) Insert(ctx context.Context, env uuid.UUID, kind, id string, value json.RawMessage) (int64, error) {
	if err := checkKind(kind); err != nil {
		return 0, err
	}
	return r.change(ctx, env, func(tx pgx.Tx, next int64) (bool, error) {
		tag, err := tx.Exec(ctx, `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
			VALUES ($1, $2, $3, $4, $5) ON CONFLICT (environment_id, kind, resource_id) DO NOTHING`,
			env, kind, id, value, next)
		if err == nil && tag.RowsAffected() == 0 {
			err = ErrExists
		}
		return err == nil, err
	})
}

// Lister lists the resources of a kind, inside a Write's transaction.
type Lister func(kind string) ([]json.RawMessage, error)

// Reader reads the environment's resources inside a Write's transaction,
// under its revision lock.
type Reader interface {
	Get(kind, id string) (json.RawMessage, bool, error)
	// Referrer is the id of a resource of kind whose value names id in
	// field, "" when none does.
	Referrer(kind, field, id string) (string, error)
}

// Write is a change checked against the other resources: Prepare and Check
// run under the environment's revision lock, with the change, so two writes
// that each check the other is absent cannot both pass, and a change made
// from what is stored (a merge patch) cannot lose another made meanwhile.
// Their errors are returned as is, and nothing changes.
type Write struct {
	Kind, ID string
	Value    json.RawMessage
	// Prepare, when set, makes Value from what is stored.
	Prepare func(r Reader) (json.RawMessage, error)
	// Create: ErrExists if the id is in use. Delete: Value is not used.
	Create, Delete bool
	// KeepNumberScale distinguishes 1 from 1.0 even if update_time
	// has not ticked yet. Other writers keep jsonb equality.
	KeepNumberScale bool
	Check           func(list Lister) error
}

type txReader struct {
	ctx context.Context
	tx  pgx.Tx
	env uuid.UUID
}

func (r txReader) Get(kind, id string) (json.RawMessage, bool, error) {
	return getIn(r.ctx, r.tx, r.env, kind, id)
}

// referenceFields name another resource (an upstream, a service...); each
// has an index (migration 000047), so finding a referrer is a lookup.
var referenceFields = []string{"upstream_id", "service_id", "plugin_config_id", "group_id"}

// referrerQuery finds a resource of kind ($2) whose field names id ($3).
// The field is in the SQL, not a parameter, for its index to serve; it is
// one of referenceFields, else the query scans (with a parameter).
func referrerQuery(field string) string {
	const pick = `SELECT resource_id FROM gateway_resources WHERE environment_id = $1 AND kind = $2 AND `
	if slices.Contains(referenceFields, field) {
		return pick + `value ? '` + field + `' AND value->>'` + field + `' = $3 ORDER BY resource_id LIMIT 1`
	}
	return pick + `value->>$4 = $3 ORDER BY resource_id LIMIT 1`
}

func (r txReader) Referrer(kind, field, id string) (string, error) {
	var ref string
	args := []any{r.env, kind, id}
	if !slices.Contains(referenceFields, field) {
		args = append(args, field)
	}
	err := r.tx.QueryRow(r.ctx, referrerQuery(field), args...).Scan(&ref)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return ref, err
}

// Write applies w; the revision moves only if something changed.
func (r *GatewayConfigRepository) Write(ctx context.Context, env uuid.UUID, w Write) (int64, error) {
	if err := checkKind(w.Kind); err != nil {
		return 0, err
	}
	write := func(tx pgx.Tx, next int64) (bool, error) {
		if w.Prepare != nil {
			value, err := w.Prepare(txReader{ctx, tx, env})
			if err != nil {
				return false, err
			}
			w.Value = value
		}
		if w.Check != nil {
			list := func(kind string) ([]json.RawMessage, error) { return listIn(ctx, tx, env, kind) }
			if err := w.Check(list); err != nil {
				return false, err
			}
		}
		return applyWrite(ctx, tx, env, next, w)
	}
	return r.change(ctx, env, write)
}

// applyWrite stores or deletes one resource in tx: whether it changed.
func applyWrite(ctx context.Context, tx pgx.Tx, env uuid.UUID, next int64, w Write) (bool, error) {
	var (
		tag pgconn.CommandTag
		err error
	)
	switch {
	case w.Delete:
		tag, err = tx.Exec(ctx, `DELETE FROM gateway_resources
			WHERE environment_id = $1 AND kind = $2 AND resource_id = $3`, env, w.Kind, w.ID)
	case w.Create:
		tag, err = tx.Exec(ctx, `INSERT INTO gateway_resources (environment_id, kind, resource_id, value, revision)
			VALUES ($1, $2, $3, $4, $5) ON CONFLICT (environment_id, kind, resource_id) DO NOTHING`,
			env, w.Kind, w.ID, w.Value, next)
		if err == nil && tag.RowsAffected() == 0 {
			err = ErrExists
		}
	default:
		query := upsertResource
		if w.KeepNumberScale {
			query += ` OR gateway_resources.value::text IS DISTINCT FROM EXCLUDED.value::text`
		}
		tag, err = tx.Exec(ctx, query, env, w.Kind, w.ID, w.Value, next)
	}
	return err == nil && tag.RowsAffected() > 0, err
}

// BatchReader reads the environment's resources while a batch is planned,
// under its revision lock.
type BatchReader interface {
	Reader
	Entries(kind string) ([]Entry, error)
}

type txBatchReader struct{ txReader }

func (r txBatchReader) Entries(kind string) ([]Entry, error) {
	if err := checkKind(kind); err != nil {
		return nil, err
	}
	return entriesIn(r.ctx, r.tx, r.env, kind)
}

// Multiple writes can fail after a successful prefix without PostgreSQL
// aborting the transaction (for example, ErrExists). A nested transaction
// is a savepoint. Keep the group atomic even when the caller handles the
// error and continues publishing. Single writes need no savepoint.
func (r *GatewayConfigRepository) multiChange(ctx context.Context, env uuid.UUID, fn func(pgx.Tx, int64) (bool, error)) (int64, error) {
	if currentPublication(ctx, r.pool, env) == nil {
		return r.change(ctx, env, fn)
	}
	return r.change(ctx, env, func(tx pgx.Tx, next int64) (bool, error) {
		group, err := tx.Begin(ctx)
		if err != nil {
			return false, err
		}
		defer group.Rollback(ctx) //nolint:errcheck
		changed, err := fn(group, next)
		if err != nil {
			return false, err
		}
		return changed, group.Commit(ctx)
	})
}

// Batch applies the writes plan makes from what is stored, as one revision:
// all of them or, on any error, none. plan runs under the environment's
// revision lock; its writes are values or deletes (no Prepare or Check).
// The revision moves only if something changed.
func (r *GatewayConfigRepository) Batch(ctx context.Context, env uuid.UUID, plan func(BatchReader) ([]Write, error)) (int64, error) {
	return r.multiChange(ctx, env, func(tx pgx.Tx, next int64) (bool, error) {
		writes, err := plan(txBatchReader{txReader{ctx, tx, env}})
		if err != nil {
			return false, err
		}
		changed := false
		for _, w := range writes {
			if err := checkKind(w.Kind); err != nil {
				return false, err
			}
			if w.Prepare != nil || w.Check != nil {
				return false, fmt.Errorf("a batch write is a value or a delete")
			}
			c, err := applyWrite(ctx, tx, env, next, w)
			if err != nil {
				return false, err
			}
			changed = changed || c
		}
		return changed, nil
	})
}

// Delete removes a resource; the revision moves only if it existed.
func (r *GatewayConfigRepository) Delete(ctx context.Context, env uuid.UUID, kind, id string) (int64, error) {
	if err := checkKind(kind); err != nil {
		return 0, err
	}
	return r.change(ctx, env, func(tx pgx.Tx, _ int64) (bool, error) {
		tag, err := tx.Exec(ctx, `DELETE FROM gateway_resources
			WHERE environment_id = $1 AND kind = $2 AND resource_id = $3`, env, kind, id)
		return tag.RowsAffected() > 0, err
	})
}

// ReplaceAll makes the environment's resources of the kinds in `all` exactly
// `all` (kind -> id -> value), in one revision; nothing moves if they already
// were. Kinds absent from `all` are left alone.
func (r *GatewayConfigRepository) ReplaceAll(ctx context.Context, env uuid.UUID, all map[string]map[string]json.RawMessage) (int64, error) {
	return r.ReplaceAllWith(ctx, env, all, nil)
}

// ReplaceAllWith includes writes to other kinds in the import transaction.
// The plan observes existing resources under the same revision lock.
func (r *GatewayConfigRepository) ReplaceAllWith(ctx context.Context, env uuid.UUID, all map[string]map[string]json.RawMessage, plan func(BatchReader) ([]Write, error)) (int64, error) {
	for kind := range all {
		if err := checkKind(kind); err != nil {
			return 0, err
		}
	}
	return r.multiChange(ctx, env, func(tx pgx.Tx, next int64) (bool, error) {
		changed := false
		if plan != nil {
			extra, err := plan(txBatchReader{txReader{ctx, tx, env}})
			if err != nil {
				return false, err
			}
			for _, w := range extra {
				if err := checkKind(w.Kind); err != nil {
					return false, err
				}
				if _, replaced := all[w.Kind]; replaced || w.Prepare != nil || w.Check != nil {
					return false, fmt.Errorf("expected a separate value or delete for %s", w.Kind)
				}
				wrote, err := applyWrite(ctx, tx, env, next, w)
				if err != nil {
					return false, err
				}
				changed = changed || wrote
			}
		}
		for kind, byID := range all {
			for id, value := range byID {
				tag, err := tx.Exec(ctx, upsertResource, env, kind, id, value, next)
				if err != nil {
					return false, err
				}
				changed = changed || tag.RowsAffected() > 0
			}
		}
		rows, err := tx.Query(ctx, `SELECT kind, resource_id FROM gateway_resources
			WHERE environment_id = $1`, env)
		if err != nil {
			return false, err
		}
		type key struct{ kind, id string }
		var gone []key
		for rows.Next() {
			var k key
			if err := rows.Scan(&k.kind, &k.id); err != nil {
				rows.Close()
				return false, err
			}
			byID, replaced := all[k.kind]
			if _, keep := byID[k.id]; replaced && !keep {
				gone = append(gone, k)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return false, err
		}
		for _, k := range gone {
			if _, err := tx.Exec(ctx, `DELETE FROM gateway_resources
				WHERE environment_id = $1 AND kind = $2 AND resource_id = $3`, env, k.kind, k.id); err != nil {
				return false, err
			}
		}
		return changed || len(gone) > 0, nil
	})
}

// Snapshot reads the environment's whole configuration and its revision,
// consistently.
func (r *GatewayConfigRepository) Snapshot(ctx context.Context, env uuid.UUID) (ConfigSnapshot, error) {
	snap, _, err := r.SnapshotSince(ctx, env, -1)
	return snap, err
}

// SnapshotSince is Snapshot when the environment's revision is past
// `known`. When it is not, it reads nothing more: changed is false and the
// snapshot holds the revision only. -1 always reads (a new environment is
// at revision 0).
func (r *GatewayConfigRepository) SnapshotSince(ctx context.Context, env uuid.UUID, known int64) (snap ConfigSnapshot, changed bool, err error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return ConfigSnapshot{}, false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only

	// The revision is the transaction's first read: what follows is of
	// that revision.
	err = tx.QueryRow(ctx, `SELECT revision FROM gateway_config_revisions WHERE environment_id = $1`, env).
		Scan(&snap.Revision)
	if err != nil && err != pgx.ErrNoRows {
		return ConfigSnapshot{}, false, err
	}
	if snap.Revision <= known {
		return snap, false, nil
	}
	out := make(map[string][]json.RawMessage, len(allKinds()))
	for _, kind := range allKinds() {
		out[kind] = []json.RawMessage{}
	}
	// The kinds every data plane takes: derived kinds (PlanKinds) are sent
	// apart, to the streams that enforce them.
	rows, err := tx.Query(ctx, `SELECT kind, value FROM gateway_resources
		WHERE environment_id = $1 AND kind = ANY($2) ORDER BY kind, resource_id`, env, allKinds())
	if err != nil {
		return ConfigSnapshot{}, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var value json.RawMessage
		if err := rows.Scan(&kind, &value); err != nil {
			return ConfigSnapshot{}, false, err
		}
		out[kind] = append(out[kind], value)
	}
	if err := rows.Err(); err != nil {
		return ConfigSnapshot{}, false, err
	}
	snap.JSON, err = json.Marshal(out)
	return snap, err == nil, err
}

// List reads the environment's resources of one kind, by id.
func (r *GatewayConfigRepository) List(ctx context.Context, env uuid.UUID, kind string) ([]json.RawMessage, error) {
	if err := checkKind(kind); err != nil {
		return nil, err
	}
	return listIn(ctx, r.pool, env, kind)
}

// querier is a pool or a transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func listIn(ctx context.Context, q querier, env uuid.UUID, kind string) ([]json.RawMessage, error) {
	rows, err := q.Query(ctx, `SELECT value FROM gateway_resources
		WHERE environment_id = $1 AND kind = $2 ORDER BY resource_id`, env, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var value json.RawMessage
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}

// Get reads one resource; found is false when there is none.
func (r *GatewayConfigRepository) Get(ctx context.Context, env uuid.UUID, kind, id string) (json.RawMessage, bool, error) {
	if err := checkKind(kind); err != nil {
		return nil, false, err
	}
	return getIn(ctx, deploymentQuery(ctx, r.pool, env), env, kind, id)
}

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func getIn(ctx context.Context, q rowQuerier, env uuid.UUID, kind, id string) (json.RawMessage, bool, error) {
	var value json.RawMessage
	err := q.QueryRow(ctx, `SELECT value FROM gateway_resources
		WHERE environment_id = $1 AND kind = $2 AND resource_id = $3`, env, kind, id).Scan(&value)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	return value, err == nil, err
}

// Entry is a resource with the id it is kept under.
type Entry struct {
	ID    string
	Value json.RawMessage
}

// Entries reads the environment's resources of one kind with their ids, by
// id: a value need not carry its id (an imported consumer has a username).
func (r *GatewayConfigRepository) Entries(ctx context.Context, env uuid.UUID, kind string) ([]Entry, error) {
	if err := checkKind(kind); err != nil {
		return nil, err
	}
	return entriesIn(ctx, r.pool, env, kind)
}

func entriesIn(ctx context.Context, q querier, env uuid.UUID, kind string) ([]Entry, error) {
	rows, err := q.Query(ctx, `SELECT resource_id, value FROM gateway_resources
		WHERE environment_id = $1 AND kind = $2 ORDER BY resource_id`, env, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.Value); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ReadAll reads an environment's resources of kinds, with their ids, and
// its revision, as one consistent view (a read-only repeatable-read
// transaction): none written meanwhile is half seen.
func (r *GatewayConfigRepository) ReadAll(ctx context.Context, env uuid.UUID, kinds []string) (map[string][]Entry, int64, error) {
	for _, kind := range kinds {
		if err := checkKind(kind); err != nil {
			return nil, 0, err
		}
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only
	var rev int64
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(revision), 0) FROM gateway_config_revisions
		WHERE environment_id = $1`, env).Scan(&rev); err != nil {
		return nil, 0, err
	}
	out := make(map[string][]Entry, len(kinds))
	for _, kind := range kinds {
		entries, err := entriesIn(ctx, tx, env, kind)
		if err != nil {
			return nil, 0, err
		}
		out[kind] = entries
	}
	return out, rev, nil
}

// Revision is the environment's configuration revision (0 before any change).
func (r *GatewayConfigRepository) Revision(ctx context.Context, env uuid.UUID) (int64, error) {
	var rev int64
	err := r.pool.QueryRow(ctx, `SELECT revision FROM gateway_config_revisions
		WHERE environment_id = $1`, env).Scan(&rev)
	if err == pgx.ErrNoRows {
		return 0, nil
	}
	return rev, err
}
