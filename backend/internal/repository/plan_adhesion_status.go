// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// CapabilityAPIPlans: the data plane enforces plans. Its stream gets the
// plans variant (bound routes, the derived plan kinds), the access
// generation, and leases.
const CapabilityAPIPlans = "api-plans"

// CapabilityCacheStartRefuse: the stream's gateway refuses to start from
// its cache without the control plane (--control-plane-cache-start=refuse).
// Each stream tells it: a restart with another mode announces none.
const CapabilityCacheStartRefuse = "cache-start-refuse"

// CacheErrorPrefix starts the error a gateway reports when it could
// neither write its cache nor remove an earlier one.
const CacheErrorPrefix = "cache:"

// The state of an API's adhesion in an environment.
const (
	// AdhesionNone: the API did not adhere there.
	AdhesionNone = "none"
	// AdhesionTransition: it adhered, and some gateway serving the
	// environment does not serve its routes under plans yet: that gateway
	// answers 503 on them.
	AdhesionTransition = "transition"
	// AdhesionActive: every gateway serving the environment enforces plans
	// and confirmed a lease at or past the revision of the API's routes.
	AdhesionActive = "active"
)

// Why a gateway holds an adhered API in transition.
const (
	// No gateway serves the environment.
	WaitNoServingNode = "no_serving_node"
	// The gateway does not enforce plans: it serves the routes' stubs.
	WaitLegacyGateway = "legacy_gateway"
	// It serves a revision before the one of the API's routes.
	WaitBehindTarget = "behind_target"
	// It confirmed no lease at or past that revision.
	WaitNoLease = "no_lease"
	// A control plane that records no streams serves it.
	WaitUndeclaredControlPlane = "undeclared_control_plane"
	// It enforces plans but may start from its cache without the
	// control plane (--control-plane-cache-start=serve).
	WaitOfflineStart = "offline_start_allowed"
	// It reported an earlier configuration left in its cache.
	WaitCacheUnsafe = "cache_unsafe"
)

// AdhesionWait is a gateway (a data plane by name; none for
// WaitNoServingNode) that holds an API in transition, and why.
type AdhesionWait struct {
	DataPlane string `json:"data_plane"`
	Reason    string `json:"reason"`
}

// AdhesionStatus is an API's adhesion state in an environment, the
// configuration revision of its routes, and what it waits for.
type AdhesionStatus struct {
	State          string         `json:"state"`
	TargetRevision int64          `json:"target_revision"`
	Waiting        []AdhesionWait `json:"waiting"`
}

// AdhesionStatus reads the adhesion state of api in env in one read-only
// repeatable-read transaction. Gateways serving env are the live streams
// of live control plane instances (past StreamTTL they count no more) and
// the data planes an unrecorded stream serves; revoked ones do not count.
func (r *ApiDeploymentRepository) AdhesionStatus(ctx context.Context, api, env uuid.UUID) (AdhesionStatus, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return AdhesionStatus{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only
	st := AdhesionStatus{State: AdhesionNone, Waiting: []AdhesionWait{}}
	args := pgx.NamedArgs{"api": api, "env": env, "ttl": StreamTTL.Seconds()}
	var adhered bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM api_plan_adhesions
			WHERE api_definition_id = @api AND environment_id = @env),
		COALESCE((SELECT MAX(revision) FROM plan_bound_routes
			WHERE environment_id = @env AND value->'plan_binding'->>'api_id' = @api::text), 0)`, args).
		Scan(&adhered, &st.TargetRevision); err != nil {
		return AdhesionStatus{}, fmt.Errorf("reading the adhesion: %w", err)
	}
	if !adhered {
		return st, nil
	}
	st.State = AdhesionTransition
	gateways, err := servingGateways(ctx, tx, env)
	if err != nil {
		return AdhesionStatus{}, err
	}
	for _, g := range gateways {
		why := ""
		switch {
		case !g.recorded:
			why = WaitUndeclaredControlPlane
		case !slices.Contains(g.caps, CapabilityAPIPlans):
			why = WaitLegacyGateway
		case !slices.Contains(g.caps, CapabilityCacheStartRefuse):
			why = WaitOfflineStart
		case g.cacheUnsafe:
			why = WaitCacheUnsafe
		case g.applied == nil || *g.applied < st.TargetRevision:
			why = WaitBehindTarget
		case g.lease == nil || *g.lease < st.TargetRevision:
			why = WaitNoLease
		}
		if why != "" {
			st.Waiting = append(st.Waiting, AdhesionWait{DataPlane: g.name, Reason: why})
		}
	}
	serving := len(gateways)
	if serving == 0 {
		st.Waiting = append(st.Waiting, AdhesionWait{Reason: WaitNoServingNode})
	}
	if len(st.Waiting) == 0 {
		st.State = AdhesionActive
	}
	return st, nil
}

// servingGateway is a gateway serving an environment: through a stream a
// live control plane records, or one an earlier control plane serves.
type servingGateway struct {
	name     string
	recorded bool
	caps     []string
	applied  *int64
	lease    *int64
	// It reported an earlier configuration left in its cache.
	cacheUnsafe bool
}

// servingGateways reads the gateways serving env through q: the live
// streams of live control plane instances (past StreamTTL they count no
// more) and the data planes an unrecorded stream serves; revoked ones do
// not count.
func servingGateways(ctx context.Context, q AdhesionQuerier, env uuid.UUID) ([]servingGateway, error) {
	args := pgx.NamedArgs{"env": env, "ttl": StreamTTL.Seconds()}
	rows, err := q.Query(ctx, `SELECT d.name, TRUE, s.capabilities, s.applied_revision, s.confirmed_lease_revision, s.cache_unsafe
		FROM data_plane_streams s JOIN data_planes d ON d.id = s.data_plane_id
		WHERE s.environment_id = @env AND d.revoked_at IS NULL AND `+openStream+`
		UNION ALL SELECT d.name, FALSE, '{}'::text[], NULL, NULL, FALSE FROM data_planes d
		WHERE d.environment_id = @env AND d.revoked_at IS NULL AND d.stream_id <> ''
			AND d.last_seen_at >= NOW() - make_interval(secs => @ttl)
			AND NOT EXISTS (SELECT 1 FROM data_plane_streams s WHERE s.data_plane_id = d.id AND s.stream_id::text = d.stream_id)
		ORDER BY 1`, args)
	if err != nil {
		return nil, fmt.Errorf("reading the gateways serving the environment: %w", err)
	}
	defer rows.Close()
	var out []servingGateway
	for rows.Next() {
		var g servingGateway
		if err := rows.Scan(&g.name, &g.recorded, &g.caps, &g.applied, &g.lease, &g.cacheUnsafe); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
