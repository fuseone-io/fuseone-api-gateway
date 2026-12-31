// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PlanVariant is the configuration a stream that enforces plans receives:
// every generic kind and the derived plan kinds, at Revision, with the
// lease state of the same read. Its plan kinds are of State.Materialized.
// Complete is false when the derived parts do not meet: a manifest naming
// a (plan, revision) absent from the plans, or access to a plan not there.
type PlanVariant struct {
	Revision int64
	JSON     json.RawMessage
	State    LeaseState
	Complete bool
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
	rows, err := tx.Query(ctx, `SELECT kind, value FROM gateway_resources
			WHERE environment_id = $1 AND kind = ANY($2)
		UNION ALL SELECT kind, value FROM plan_projection_resources WHERE environment_id = $1
		ORDER BY 1, 2`, env, allKinds())
	if err != nil {
		return PlanVariant{}, err
	}
	for rows.Next() {
		var kind string
		var value json.RawMessage
		if err := rows.Scan(&kind, &value); err != nil {
			rows.Close()
			return PlanVariant{}, err
		}
		out[kind] = append(out[kind], value)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return PlanVariant{}, err
	}
	if v.Complete, err = planSetComplete(out); err != nil {
		return PlanVariant{}, err
	}
	v.JSON, err = json.Marshal(out)
	return v, err
}

// planSetComplete tells whether every plan pair a manifest names and every
// plan an access names is among the plans, at that revision.
func planSetComplete(out map[string][]json.RawMessage) (bool, error) {
	plans := map[string]int{}
	for _, raw := range out["plans"] {
		var p struct {
			ID       string `json:"id"`
			Revision int    `json:"revision"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return false, fmt.Errorf("derived plan: %w", err)
		}
		plans[p.ID] = p.Revision
	}
	for _, raw := range out["plan_manifests"] {
		var m planManifest
		if err := json.Unmarshal(raw, &m); err != nil {
			return false, fmt.Errorf("derived manifest: %w", err)
		}
		for _, pair := range m.Plans {
			if rev, ok := plans[pair.PlanID.String()]; !ok || rev != pair.Revision {
				return false, nil
			}
		}
	}
	for _, raw := range out["plan_access"] {
		var a projectedAccess
		if err := json.Unmarshal(raw, &a); err != nil {
			return false, fmt.Errorf("derived access: %w", err)
		}
		if _, ok := plans[a.PlanID.String()]; !ok {
			return false, nil
		}
	}
	return true, nil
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
