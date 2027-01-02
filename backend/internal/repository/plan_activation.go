// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PlansEnvironmentState is what an environment's plans activation depends
// on: whether an API adhered there, its offline window, and the connected
// gateways that serve it without enforcing plans.
type PlansEnvironmentState struct {
	AdheredAPIs           int            `json:"adhered_apis"`
	OfflineWindowAccepted bool           `json:"offline_window_accepted"`
	OfflineWindowSeconds  *int           `json:"offline_window_seconds"`
	NotReady              []AdhesionWait `json:"not_ready"`
	// PlansSnapshot is the environment's plans snapshot against its
	// budget, as last measured.
	PlansSnapshot PlansSnapshotState `json:"plans_snapshot"`
}

// PlansEnvironment reads env's plans state, in the publication in env
// when ctx runs in one. A gateway holds an activation when it does not
// announce plans, may start from its cache without the control plane,
// reported an earlier configuration left in its cache, or an earlier
// control plane serves it.
func (r *ApiDeploymentRepository) PlansEnvironment(ctx context.Context, env uuid.UUID) (PlansEnvironmentState, error) {
	q := r.publicationQuerier(ctx, env)
	st := PlansEnvironmentState{NotReady: []AdhesionWait{}}
	capacity := SnapshotCapacity{BudgetBytes: PlanSnapshotBudget}
	var measured *time.Time
	if err := q.QueryRow(ctx, `SELECT
		(SELECT COUNT(*) FROM api_plan_adhesions WHERE environment_id = $1),
		COALESCE((SELECT plans_offline_window_seconds IS NOT NULL AND plans_window_accepted_at IS NOT NULL
			FROM environments WHERE id = $1), FALSE),
		(SELECT plans_offline_window_seconds FROM environments WHERE id = $1),
		COALESCE((SELECT stored_bytes FROM plan_snapshot_capacity WHERE environment_id = $1), 0),
		COALESCE((SELECT message_bytes FROM plan_snapshot_capacity WHERE environment_id = $1), 0),
		(SELECT checked_at FROM plan_snapshot_capacity WHERE environment_id = $1)`, env).
		Scan(&st.AdheredAPIs, &st.OfflineWindowAccepted, &st.OfflineWindowSeconds,
			&capacity.StoredBytes, &capacity.MessageBytes, &measured); err != nil {
		return PlansEnvironmentState{}, fmt.Errorf("reading the environment's plans: %w", err)
	}
	if measured != nil {
		capacity.MeasuredAt = *measured
	}
	st.PlansSnapshot = capacity.State()
	gateways, err := servingGateways(ctx, q, env)
	if err != nil {
		return PlansEnvironmentState{}, err
	}
	for _, g := range gateways {
		switch {
		case !g.recorded:
			st.NotReady = append(st.NotReady, AdhesionWait{DataPlane: g.name, Reason: WaitUndeclaredControlPlane})
		case !slices.Contains(g.caps, CapabilityAPIPlans):
			st.NotReady = append(st.NotReady, AdhesionWait{DataPlane: g.name, Reason: WaitLegacyGateway})
		case !slices.Contains(g.caps, CapabilityCacheStartRefuse):
			st.NotReady = append(st.NotReady, AdhesionWait{DataPlane: g.name, Reason: WaitOfflineStart})
		case g.cacheUnsafe:
			st.NotReady = append(st.NotReady, AdhesionWait{DataPlane: g.name, Reason: WaitCacheUnsafe})
		}
	}
	return st, nil
}

// AcceptPlansWindow records, in the publication in env, an operator's
// acceptance of env's offline window.
func (r *ApiDeploymentRepository) AcceptPlansWindow(ctx context.Context, env uuid.UUID, seconds int, by uuid.UUID) error {
	p := currentPublication(ctx, r.pool, env)
	if p == nil {
		return fmt.Errorf("the window is accepted in a publication")
	}
	tag, err := p.tx.Exec(ctx, `UPDATE environments SET plans_offline_window_seconds = $2,
		plans_window_accepted_by = $3, plans_window_accepted_at = NOW(), updated_at = NOW() WHERE id = $1`,
		env, seconds, by)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("environment %s not found", env)
	}
	return nil
}

// RecordDeploymentPlans records, in the publication in env, the plans
// api's deployment there serves: the latest revision of each plan
// published or deprecated now. Pairs that stay are left as they are, so
// that a redeployment with the same plans advances no access generation
// on their account.
func (r *ApiDeploymentRepository) RecordDeploymentPlans(ctx context.Context, api, env uuid.UUID) error {
	p := currentPublication(ctx, r.pool, env)
	if p == nil {
		return fmt.Errorf("a deployment's plans are recorded in a publication")
	}
	removed, err := changedPlans(ctx, p.tx, `DELETE FROM api_deployment_plans dp USING api_deployments d
		WHERE d.id = dp.api_deployment_id AND d.api_definition_id = $1 AND d.environment_id = $2
			AND NOT EXISTS (SELECT 1 FROM plans pl WHERE pl.id = dp.plan_id AND pl.api_definition_id = $1
				AND pl.status IN ('published', 'deprecated') AND pl.latest_revision = dp.revision)
		RETURNING dp.plan_id`, api, env)
	if err != nil {
		return err
	}
	added, err := changedPlans(ctx, p.tx, `INSERT INTO api_deployment_plans (api_deployment_id, plan_id, revision)
		SELECT d.id, pl.id, pl.latest_revision FROM api_deployments d
		JOIN plans pl ON pl.api_definition_id = d.api_definition_id
		WHERE d.api_definition_id = $1 AND d.environment_id = $2
			AND pl.status IN ('published', 'deprecated') AND pl.latest_revision IS NOT NULL
		ORDER BY pl.id
		ON CONFLICT (api_deployment_id, plan_id) DO NOTHING
		RETURNING plan_id`, api, env)
	if err != nil {
		return err
	}
	return advancePlanVersions(ctx, p.tx, append(removed, added...))
}

// LockPlansOf takes, in the publication in env, the rows of api's plans,
// in one order, before anything of the publication advances an access
// generation. Every other writer of a plan's access takes the plan's row
// first too (closing, publishing, subscribing), so a deployment that
// changes what the plans serve queues behind them, or they behind it,
// never both.
func (r *ApiDeploymentRepository) LockPlansOf(ctx context.Context, api, env uuid.UUID) error {
	p := currentPublication(ctx, r.pool, env)
	if p == nil {
		return fmt.Errorf("a deployment's plans are locked in a publication")
	}
	_, err := p.tx.Exec(ctx, `SELECT 1 FROM plans WHERE api_definition_id = $1 ORDER BY id FOR NO KEY UPDATE`, api)
	return err
}

// changedPlans runs a write of deployment plans that returns the plan of
// each row it wrote.
func changedPlans(ctx context.Context, tx pgx.Tx, query string, args ...any) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// advancePlanVersions gives a new version, hence a new ETag, to each plan
// whose serving deployments changed: what a plan is read as includes where
// it is served, and a condition on what was read must fail once it moved.
func advancePlanVersions(ctx context.Context, tx pgx.Tx, plans []uuid.UUID) error {
	if len(plans) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE plans SET version = version + 1 WHERE id = ANY($1)`, plans)
	return err
}
