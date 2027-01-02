// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"reflect"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/fuseone/api-gateway/internal/jsonvalue"
)

// PlanVariant is the configuration a stream that enforces plans receives:
// every generic kind and the derived plan kinds, at Revision, with the
// lease state of the same read. Its plan kinds are of State.Materialized.
// Complete means a converged projection matches the whole effective set,
// including the manifest of a deployment with no effective plans.
type PlanVariant struct {
	Revision int64
	JSON     json.RawMessage
	State    LeaseState
	Complete bool
	// Protection is a digest of what in the variant can protect or
	// restrict a call: every resource but those that only route
	// (routingOnly), a route bound to a plan included.
	Protection [32]byte
}

// PlanVariant reads env's plans variant in one read-only repeatable-read
// transaction: the lease state first, then both kinds of resources.
func (r *PlanRepository) PlanVariant(ctx context.Context, env uuid.UUID) (PlanVariant, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return PlanVariant{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only
	state, err := leaseStateIn(ctx, tx, env)
	if err != nil {
		return PlanVariant{}, err
	}
	v := PlanVariant{Revision: state.ConfigRevision, State: state}
	kinds := append(allKinds(), PlanKinds...)
	out := make(map[string][]json.RawMessage, len(kinds))
	for _, k := range kinds {
		out[k] = []json.RawMessage{}
	}
	// Internal references alone cannot reveal a missing manifest or
	// subscription. Check against the same transaction's effective set.
	// A pending projection can be streamed but cannot grant access.
	var expected PlanProjection
	if state.HasGeneration && state.Desired == state.Materialized && !state.NeedsProjection {
		expected, err = readProjectionIn(ctx, tx, env)
		if err != nil {
			return PlanVariant{}, err
		}
		v.Complete = true
	}

	// The resource order is part of the variant: the gateway uses the
	// route index to break ties. Match SnapshotSince even on legacy routes.
	// A bound route is stored as its stub: this stream gets the route,
	// when both forms carry the same binding. Otherwise the stub goes and
	// nothing is granted.
	rows, err := tx.Query(ctx, `SELECT g.kind, g.resource_id, g.value, b.value FROM gateway_resources g
        LEFT JOIN plan_bound_routes b ON b.environment_id = g.environment_id AND b.kind = g.kind AND b.resource_id = g.resource_id
        WHERE g.environment_id = $1 AND g.kind = ANY($2)
        UNION ALL SELECT kind, resource_id, value, NULL FROM plan_projection_resources WHERE environment_id = $1
        ORDER BY 1, 2`, env, allKinds())
	if err != nil {
		return PlanVariant{}, err
	}
	defer rows.Close()
	protection := sha256.New()
	for rows.Next() {
		var kind, id string
		var value, real json.RawMessage
		if err := rows.Scan(&kind, &id, &value, &real); err != nil {
			return PlanVariant{}, err
		}
		bound := false
		if kind == "routes" {
			var use bool
			if value, use, bound = boundRoute(value, real); !use {
				v.Complete = false
			}
		}
		if bound || !routingOnly[kind] {
			for _, part := range [][]byte{[]byte(kind), []byte(id), value} {
				_, _ = protection.Write([]byte{byte(len(part) >> 24), byte(len(part) >> 16), byte(len(part) >> 8), byte(len(part))})
				_, _ = protection.Write(part)
			}
		}
		out[kind] = append(out[kind], value)
		if byID, derived := expected.Kinds[kind]; derived && v.Complete {
			want, ok := byID[id]
			v.Complete = ok && sameResource(want, value)
			delete(byID, id)
		}
	}
	if err := rows.Err(); err != nil {
		return PlanVariant{}, err
	}
	for _, remaining := range expected.Kinds {
		if len(remaining) != 0 {
			v.Complete = false
		}
	}
	copy(v.Protection[:], protection.Sum(nil))
	v.JSON, err = json.Marshal(out)
	return v, err
}

// routingOnly are the kinds that only take a call somewhere: a change to
// them (outside a route bound to a plan) neither protects nor restricts
// one. Every other kind can: consumers, services, plugin configs, global
// rules, platform flows, WAF profiles, lists, secrets, plugin metadata,
// consumer groups and the plan kinds.
var routingOnly = map[string]bool{"routes": true, "upstreams": true, "ssls": true, "protos": true, "stream_routes": true}

// boundRoute is what a plans stream gets of a stored route and its bound
// form (nil when none): the bound form when both carry one binding, the
// stored one otherwise; false when they disagree. bound: either form
// names a plan binding.
func boundRoute(stored, real json.RawMessage) (_ json.RawMessage, use, bound bool) {
	var s, r struct {
		PlanBinding json.RawMessage `json:"plan_binding"`
	}
	if json.Unmarshal(stored, &s) != nil {
		return stored, false, true
	}
	if real == nil {
		return stored, s.PlanBinding == nil, s.PlanBinding != nil
	}
	if json.Unmarshal(real, &r) != nil || s.PlanBinding == nil || !sameResource(s.PlanBinding, r.PlanBinding) {
		return stored, false, true
	}
	return real, true, true
}

// Postgres jsonb can reorder object members and change whitespace. Keep
// all numbers exact, in particular deployment revisions above 2^53.
func sameResource(want, stored json.RawMessage) bool {
	var a, b any
	return jsonvalue.Decode(want, &a) == nil && jsonvalue.Decode(stored, &b) == nil && reflect.DeepEqual(a, b)
}

// PendingProjections lists the environments whose access generation is
// ahead of its projection, or that have a deployment in plans mode with
// nothing materialized yet.
func (r *PlanRepository) PendingProjections(ctx context.Context) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx, `SELECT environment_id FROM plan_access_generations g
		WHERE g.desired > g.materialized
		   OR (g.materialized = 0 AND EXISTS (SELECT FROM api_deployments d
				WHERE d.environment_id = g.environment_id AND d.auth_mode = 'plans'))
		ORDER BY environment_id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}
