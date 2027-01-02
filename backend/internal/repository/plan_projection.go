// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// PlanKinds are the gateway resources derived from plans, written by the
// projection alone: no generic write, import, restore or export takes them
// (they are not in allKinds), and the snapshot every data plane receives
// leaves them out.
var PlanKinds = []string{"plan_manifests", "plans", "plan_access"}

// planProjectionBudget bounds the full stored JSON snapshot including
// ordinary resources. The CP must also measure each final wire variant.
var planProjectionBudget = 32 << 20

var (
	// ErrProjectionStale: the access generation moved since the projection
	// was read. It is discarded; read again.
	ErrProjectionStale = errors.New("plan projection: the access generation moved since it was read")
	// ErrProjectionBusy: the environment's locks were held past the
	// projection's wait (SetProjectionLockWait); nothing is written.
	ErrProjectionBusy = errors.New("plan projection: the environment is locked by another writer")
	// ErrProjectionTooLarge: the projection is over budget. Nothing is
	// stored and the previous projection gets no new generation.
	ErrProjectionTooLarge = errors.New("plan projection: too large to serve")
)

// Lease refusals, in the order LeaseState.Grantable checks them.
var (
	ErrLeaseNoRevision   = errors.New("lease: the environment has no configuration revision")
	ErrLeaseNoGeneration = errors.New("lease: the environment has no access generation")
	ErrLeaseNotConverged = errors.New("lease: the access generation is not materialized")
	ErrLeaseNoWindow     = errors.New("lease: no offline window accepted")
)

// LeaseState is what a lease is granted from, read at once: the
// configuration revision, the access generations and whether their row
// exists (a missing row is not a converged 0,0), the accepted offline
// window and the database's time.
type LeaseState struct {
	HasRevision    bool
	ConfigRevision int64
	HasGeneration  bool
	Desired        int64
	Materialized   int64
	// Incarnation identifies the generation row: a row recreated with the
	// same counters is another one.
	Incarnation     uuid.UUID
	WindowSeconds   int
	WindowAccepted  bool
	NeedsProjection bool
	Now             time.Time
}

// Grantable is nil when a lease may be granted from s.
func (s LeaseState) Grantable() error {
	switch {
	case !s.HasRevision:
		return ErrLeaseNoRevision
	case !s.HasGeneration:
		return ErrLeaseNoGeneration
	case s.NeedsProjection || s.Desired != s.Materialized:
		return ErrLeaseNotConverged
	case !s.WindowAccepted || s.WindowSeconds < 300 || s.WindowSeconds > 86400:
		return ErrLeaseNoWindow
	}
	return nil
}

// LeaseState reads env's lease state in one read-only repeatable-read
// transaction. Each part's absence is told apart from a zero.
func (r *PlanRepository) LeaseState(ctx context.Context, env uuid.UUID) (LeaseState, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return LeaseState{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only
	return leaseStateIn(ctx, tx, env)
}

// leaseStateIn reads env's lease state in tx.
func leaseStateIn(ctx context.Context, tx pgx.Tx, env uuid.UUID) (LeaseState, error) {
	var s LeaseState
	var rev, desired, materialized, window *int64
	var incarnation *uuid.UUID
	var accepted *time.Time
	err := tx.QueryRow(ctx, `SELECT
			(SELECT revision FROM gateway_config_revisions WHERE environment_id = e.id),
			g.desired, g.materialized, g.incarnation,
			e.plans_offline_window_seconds::bigint, e.plans_window_accepted_at, NOW(),
            CASE WHEN g.materialized=0 THEN EXISTS(
                SELECT FROM api_deployments d WHERE d.environment_id=e.id AND d.auth_mode='plans')
                ELSE FALSE END
		FROM environments e LEFT JOIN plan_access_generations g ON g.environment_id = e.id
		WHERE e.id = $1`, env).Scan(&rev, &desired, &materialized, &incarnation, &window, &accepted, &s.Now, &s.NeedsProjection)
	if errors.Is(err, pgx.ErrNoRows) {
		return LeaseState{}, fmt.Errorf("%w: %s", ErrEnvironmentNotFound, env)
	}
	if err != nil {
		return LeaseState{}, err
	}
	if rev != nil {
		s.HasRevision, s.ConfigRevision = true, *rev
	}
	if desired != nil && materialized != nil && incarnation != nil {
		s.HasGeneration, s.Desired, s.Materialized, s.Incarnation = true, *desired, *materialized, *incarnation
	}
	if window != nil {
		s.WindowSeconds = int(*window)
	}
	s.WindowAccepted = accepted != nil
	return s, nil
}

// PlanProjection is env's derived plan resources at the access generation
// they were read at: kind -> resource id -> value.
type PlanProjection struct {
	Environment uuid.UUID
	Generation  int64
	incarnation uuid.UUID
	Kinds       map[string]map[string]json.RawMessage
}

// planSnapshotBytes is the exact encoded length of the object of resource
// arrays in this transaction: the framing counted once, each jsonb value
// streamed through the JSON encoder used for gateway snapshots, so
// escaping, empty arrays and separators are accounted for without a second
// full copy. Any length past limit once the count goes past it.
func planSnapshotBytes(ctx context.Context, tx pgx.Tx, env uuid.UUID, limit int) (int, error) {
	kinds := append(allKinds(), PlanKinds...)
	empty := make(map[string][]json.RawMessage, len(kinds))
	for _, k := range kinds {
		empty[k] = []json.RawMessage{}
	}
	frame, err := json.Marshal(empty)
	if err != nil {
		return 0, err
	}
	n := len(frame)
	rows, err := tx.Query(ctx, `SELECT kind,value FROM gateway_resources WHERE environment_id=$1 AND kind=ANY($2)
        UNION ALL SELECT kind,value FROM plan_projection_resources WHERE environment_id=$1`, env, allKinds())
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	seen := make(map[string]bool, len(kinds))
	for rows.Next() {
		var kind string
		var raw json.RawMessage
		if err := rows.Scan(&kind, &raw); err != nil {
			return 0, err
		}
		b, err := json.Marshal(raw)
		if err != nil {
			return 0, err
		}
		if seen[kind] {
			n++
		}
		seen[kind] = true
		n += len(b)
		if n > limit {
			return n, nil
		}
	}
	return n, rows.Err()
}

type planPair struct {
	PlanID   uuid.UUID `json:"plan_id"`
	Revision int       `json:"revision"`
}

type planManifest struct {
	ID                    uuid.UUID       `json:"id"`
	DeploymentID          uuid.UUID       `json:"deployment_id"`
	DeploymentRevision    int64           `json:"deployment_revision"`
	KeyHeader             string          `json:"key_header"`
	KeyQuery              *string         `json:"key_query"`
	UpstreamAuthorization string          `json:"upstream_authorization"`
	PreviousKeyHeaders    []string        `json:"previous_key_headers"`
	Filter                json.RawMessage `json:"filter"`
	Plans                 []planPair      `json:"plans"`
}

type projectedPlan struct {
	ID       uuid.UUID       `json:"id"`
	Revision int             `json:"revision"`
	APIID    uuid.UUID       `json:"api_id"`
	Security string          `json:"security"`
	Status   string          `json:"status"`
	Filter   json.RawMessage `json:"filter"`
	Flows    json.RawMessage `json:"flows"`
}

type projectedKey struct {
	ID        uuid.UUID `json:"id"`
	Verifier  string    `json:"verifier"`
	NotBefore string    `json:"not_before"`
	NotAfter  *string   `json:"not_after"`
}

type projectedAccess struct {
	ID            uuid.UUID      `json:"id"`
	PlanID        uuid.UUID      `json:"plan_id"`
	ApplicationID uuid.UUID      `json:"application_id"`
	APIID         uuid.UUID      `json:"api_id"`
	Keys          []projectedKey `json:"keys"`
}

func rawOrNull(b []byte) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage("null")
	}
	return b
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// ReadProjection reads env's effective plan access, as one consistent view
// with the generation it is of. It never locks.
//
// The manifest set is the APIs deployed in plans mode there (an adhesion
// alone grants nothing). A deployed pair is effective while its plan is
// published or deprecated. A subscription is effective while accepted, of
// an active application whose owner is active and not retired, on an
// api_key plan effective in its API's manifest; each live key carries its
// whole interval: from the later of the subscription start and the key's
// creation to the earliest of the subscription end, expiry and grace.
func (r *PlanRepository) ReadProjection(ctx context.Context, env uuid.UUID) (PlanProjection, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return PlanProjection{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only

	return readProjectionIn(ctx, tx, env)
}

// readProjectionIn also lets a variant check its stored rows against the
// effective set using the same snapshot and the same projection rules.
func readProjectionIn(ctx context.Context, tx pgx.Tx, env uuid.UUID) (PlanProjection, error) {
	p := PlanProjection{Environment: env, Kinds: map[string]map[string]json.RawMessage{}}
	for _, k := range PlanKinds {
		p.Kinds[k] = map[string]json.RawMessage{}
	}
	// Absence is never a converged generation. Only a writer that
	// changes authoritative access can initialize a generation.
	err := tx.QueryRow(ctx, `SELECT desired,incarnation FROM plan_access_generations
        WHERE environment_id=$1`, env).Scan(&p.Generation, &p.incarnation)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlanProjection{}, ErrLeaseNoGeneration
	}
	if err != nil {
		return PlanProjection{}, err
	}

	manifests := map[uuid.UUID]*planManifest{}
	rows, err := tx.Query(ctx, `SELECT d.api_definition_id,d.id,d.revision,
        d.plan_settings_snapshot->>'key_header', d.plan_settings_snapshot->>'upstream_authorization',
        d.plan_settings_snapshot->'filter'
        FROM api_deployments d WHERE d.environment_id=$1 AND d.auth_mode='plans'`, env)
	if err != nil {
		return PlanProjection{}, err
	}
	for rows.Next() {
		m := &planManifest{PreviousKeyHeaders: []string{}, Plans: []planPair{}}
		var filter []byte
		if err := rows.Scan(&m.ID, &m.DeploymentID, &m.DeploymentRevision, &m.KeyHeader,
			&m.UpstreamAuthorization, &filter); err != nil {
			rows.Close()
			return PlanProjection{}, err
		}
		m.Filter = rawOrNull(filter)
		manifests[m.ID] = m
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return PlanProjection{}, err
	}

	// Effective api_key plans, by API.
	keyed := map[uuid.UUID]bool{}
	rows, err = tx.Query(ctx, `SELECT dp.api_definition_id, dp.plan_id, dp.revision, p.security, p.status, r.body
		FROM api_deployment_plans dp
		JOIN api_deployments d ON d.id = dp.api_deployment_id
		JOIN plans p ON p.id = dp.plan_id
		JOIN plan_revisions r ON r.plan_id = dp.plan_id AND r.revision = dp.revision
		WHERE d.environment_id = $1 AND d.auth_mode = 'plans' AND p.status IN ('published', 'deprecated')
		ORDER BY dp.plan_id`, env)
	if err != nil {
		return PlanProjection{}, err
	}
	for rows.Next() {
		var pl projectedPlan
		var body []byte
		if err := rows.Scan(&pl.APIID, &pl.ID, &pl.Revision, &pl.Security, &pl.Status, &body); err != nil {
			rows.Close()
			return PlanProjection{}, err
		}
		var rules struct {
			Filter json.RawMessage `json:"filter"`
			Flows  json.RawMessage `json:"flows"`
		}
		if err := json.Unmarshal(body, &rules); err != nil {
			rows.Close()
			return PlanProjection{}, fmt.Errorf("plan %s revision %d: %w", pl.ID, pl.Revision, err)
		}
		pl.Filter = rawOrNull(rules.Filter)
		pl.Flows = rules.Flows
		if len(bytes.TrimSpace(pl.Flows)) == 0 || bytes.Equal(bytes.TrimSpace(pl.Flows), []byte("null")) {
			pl.Flows = json.RawMessage("[]")
		}
		v, err := json.Marshal(pl)
		if err != nil {
			rows.Close()
			return PlanProjection{}, err
		}
		p.Kinds["plans"][pl.ID.String()] = v
		manifests[pl.APIID].Plans = append(manifests[pl.APIID].Plans, planPair{pl.ID, pl.Revision})
		if pl.Security == "api_key" {
			keyed[pl.ID] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return PlanProjection{}, err
	}
	for api, m := range manifests {
		v, err := json.Marshal(m)
		if err != nil {
			return PlanProjection{}, err
		}
		p.Kinds["plan_manifests"][api.String()] = v
	}

	access := map[uuid.UUID]*projectedAccess{}
	rows, err = tx.Query(ctx, `SELECT s.id, s.plan_id, s.application_id, s.api_definition_id,
			k.id, k.verifier, GREATEST(s.starts_at, k.created_at), LEAST(s.ends_at, k.expires_at, k.grace_until)
		FROM plan_subscriptions s
		JOIN applications a ON a.id = s.application_id AND a.status = 'active'
		JOIN users u ON u.id = a.owner_id AND u.is_active AND (to_jsonb(u) ->> 'retired_at') IS NULL
		LEFT JOIN plan_keys k ON k.subscription_id = s.id AND k.revoked_at IS NULL
		WHERE s.environment_id = $1 AND s.status = 'accepted'
		ORDER BY s.id, k.created_at, k.id`, env)
	if err != nil {
		return PlanProjection{}, err
	}
	for rows.Next() {
		var sub, plan, app, api uuid.UUID
		var keyID *uuid.UUID
		var verifier *string
		var notBefore, notAfter *time.Time
		if err := rows.Scan(&sub, &plan, &app, &api, &keyID, &verifier, &notBefore, &notAfter); err != nil {
			rows.Close()
			return PlanProjection{}, err
		}
		if !keyed[plan] {
			continue
		}
		a := access[sub]
		if a == nil {
			a = &projectedAccess{ID: sub, PlanID: plan, ApplicationID: app, APIID: api, Keys: []projectedKey{}}
			access[sub] = a
		}
		if keyID == nil {
			continue
		}
		// The effective start is the later of the two starts, and the
		// end is the earliest of expiry, grace and subscription end.
		// Keep only intersections with at least one full millisecond
		// for the gateway, without dropping the subscription itself.
		if notAfter != nil {
			first := notBefore.Truncate(time.Millisecond)
			if first.Before(*notBefore) {
				first = first.Add(time.Millisecond)
			}
			if !first.Before(notAfter.Truncate(time.Millisecond)) {
				continue
			}
		}
		k := projectedKey{ID: *keyID, Verifier: *verifier, NotBefore: stamp(*notBefore)}
		if notAfter != nil {
			s := stamp(*notAfter)
			k.NotAfter = &s
		}
		a.Keys = append(a.Keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return PlanProjection{}, err
	}
	for id, a := range access {
		v, err := json.Marshal(a)
		if err != nil {
			return PlanProjection{}, err
		}
		p.Kinds["plan_access"][id.String()] = v
	}
	return p, nil
}

// StoreProjection stores p if env's access generation is still the one p
// was read at, under the environment's revision lock (taken first), and
// moves materialized to it in the same transaction. The configuration
// revision moves only if a derived resource changed. It reports whether it
// stored anything: false when that generation is materialized already.
// A generation that moved is ErrProjectionStale: nothing is written.
func (r *PlanRepository) StoreProjection(ctx context.Context, p PlanProjection) (bool, error) {
	stored, err := r.storeProjection(ctx, p)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "55P03" { // lock_not_available
		return false, fmt.Errorf("%w: %s", ErrProjectionBusy, p.Environment)
	}
	return stored, err
}

func (r *PlanRepository) storeProjection(ctx context.Context, p PlanProjection) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	// The projection changes no size the budget counts: its check at
	// commit leaves this transaction out (migration 000077).
	if _, err := tx.Exec(ctx, `SELECT set_config('fuseone.plan_projection', 'on', true)`); err != nil {
		return false, err
	}
	if r.lockWait > 0 {
		if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`,
			fmt.Sprintf("%dms", max(r.lockWait.Milliseconds(), 1))); err != nil {
			return false, err
		}
	}

	created, err := tx.Exec(ctx, `INSERT INTO gateway_config_revisions (environment_id)
		SELECT id FROM environments WHERE id = $1 FOR KEY SHARE
		ON CONFLICT DO NOTHING`, p.Environment)
	if err != nil {
		return false, err
	}
	var current int64
	if err := tx.QueryRow(ctx, `SELECT revision FROM gateway_config_revisions
		WHERE environment_id = $1 FOR UPDATE`, p.Environment).Scan(&current); errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("%w: %s", ErrEnvironmentNotFound, p.Environment)
	} else if err != nil {
		return false, err
	}
	// The generation last. Waiting here waits for an access change in
	// flight, which then moves desired: the swap below refuses.
	var desired, materialized int64
	var incarnation uuid.UUID
	err = tx.QueryRow(ctx, `SELECT desired,materialized,incarnation FROM plan_access_generations
        WHERE environment_id=$1 FOR UPDATE`, p.Environment).Scan(&desired, &materialized, &incarnation)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrLeaseNoGeneration
	}
	if err != nil {
		return false, err
	}
	if incarnation != p.incarnation || desired != p.Generation {
		return false, ErrProjectionStale
	}
	if created.RowsAffected() > 0 && materialized != 0 {
		// Loss of a previously published revision requires recovery.
		return false, ErrLeaseNoRevision
	}
	if materialized == p.Generation {
		if materialized == 0 && len(p.Kinds["plan_manifests"]) > 0 {
			return false, ErrLeaseNotConverged
		}
		// Do not commit a synthetic revision on a no-op.
		return false, nil
	}

	next := current + 1
	changed := false
	for _, kind := range PlanKinds {
		byID := p.Kinds[kind]
		ids := make([]string, 0, len(byID))
		for id := range byID {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			tag, err := tx.Exec(ctx, `INSERT INTO plan_projection_resources (environment_id,kind,resource_id,value,revision)
                    VALUES ($1,$2,$3,$4,$5) ON CONFLICT(environment_id,kind,resource_id) DO UPDATE
                    SET value=EXCLUDED.value, revision=EXCLUDED.revision
                    WHERE plan_projection_resources.value IS DISTINCT FROM EXCLUDED.value`,
				p.Environment, kind, id, byID[id], next)
			if err != nil {
				return false, err
			}
			changed = changed || tag.RowsAffected() > 0
		}
		tag, err := tx.Exec(ctx, `DELETE FROM plan_projection_resources
			WHERE environment_id = $1 AND kind = $2 AND NOT (resource_id = ANY($3))`, p.Environment, kind, ids)
		if err != nil {
			return false, err
		}
		changed = changed || tag.RowsAffected() > 0
	}
	// An empty projection must always be removable, even when the
	// legacy-only snapshot is larger than the plans budget.
	n, err := planSnapshotBytes(ctx, tx, p.Environment, planProjectionBudget)
	if err != nil {
		return false, err
	}
	if len(p.Kinds["plan_manifests"]) != 0 && n > planProjectionBudget {
		return false, ErrProjectionTooLarge
	}
	// What the environment holds now, for its capacity (last: the
	// capacity row comes after the generation, as for every writer).
	if _, err := tx.Exec(ctx, recordCapacity, p.Environment, n); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE plan_access_generations SET materialized=$2, updated_at=NOW()
        WHERE environment_id=$1`, p.Environment, p.Generation); err != nil {
		return false, err
	}
	if changed {
		if _, err := tx.Exec(ctx, `UPDATE gateway_config_revisions SET revision = $2, updated_at = NOW()
			WHERE environment_id = $1`, p.Environment, next); err != nil {
			return false, err
		}
	}
	// The materialized generation moved even when no resource did: a data
	// plane confirms generations too.
	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, ConfigChannel, p.Environment.String()); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// recordCapacity records env's stored snapshot ($2 bytes) and its largest
// message (migration 000077).
const recordCapacity = `INSERT INTO plan_snapshot_capacity AS c (environment_id, stored_bytes, message_bytes)
	SELECT e.id, $2, plan_message_len($2 + COALESCE((SELECT sum(GREATEST(b.value_bytes - g.value_bytes, 0))
		FROM plan_bound_routes b JOIN gateway_resources g USING (environment_id, kind, resource_id)
		WHERE b.environment_id = e.id), 0)::bigint, octet_length(e.slug))
	FROM environments e WHERE e.id = $1
	ON CONFLICT (environment_id) DO UPDATE SET stored_bytes = EXCLUDED.stored_bytes,
		message_bytes = EXCLUDED.message_bytes, checked_at = NOW()`

// planProjectionAttempts bounds Project's retries on a stale read.
const planProjectionAttempts = 5

// Project reads and stores env's projection until a read is not stale, and
// returns the generation materialized.
func (r *PlanRepository) Project(ctx context.Context, env uuid.UUID) (int64, error) {
	for attempt := 0; ; attempt++ {
		p, err := r.ReadProjection(ctx, env)
		if err != nil {
			return 0, err
		}
		_, err = r.StoreProjection(ctx, p)
		if errors.Is(err, ErrProjectionStale) && attempt+1 < planProjectionAttempts {
			continue
		}
		if err != nil {
			return 0, err
		}
		return p.Generation, nil
	}
}
