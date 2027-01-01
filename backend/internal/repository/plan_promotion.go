// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/fuseone/api-gateway/internal/model"
)

// PlanPair is a plan at a revision, as a deployment serves it.
type PlanPair struct {
	Plan     uuid.UUID `json:"plan_id"`
	Revision int       `json:"revision"`
}

// DeploymentPlans is what governs access in a deployment besides its
// definition: its mode and, in plans mode, the API's technical settings
// and the plan revisions it serves (none is a deployment serving no plan).
type DeploymentPlans struct {
	Mode     string
	Settings json.RawMessage
	Pairs    []PlanPair
}

// Plans reports whether the deployment is in plans mode.
func (d *DeploymentPlans) Plans() bool { return d != nil && d.Mode == model.AuthModePlans }

// DeploymentState reads api's deployment in env in one statement: its
// definition and what governs its access. In the publication in env when
// ctx runs in one. Nil, nil when the API is not deployed there.
func (r *ApiDeploymentRepository) DeploymentState(ctx context.Context, api, env uuid.UUID) (json.RawMessage, *DeploymentPlans, error) {
	var definition, settings, pairs []byte
	var mode string
	err := deploymentQuery(ctx, r.pool, env).QueryRow(ctx, `SELECT d.definition_snapshot, d.auth_mode, d.plan_settings_snapshot,
			COALESCE((SELECT jsonb_agg(jsonb_build_object('plan_id', dp.plan_id, 'revision', dp.revision) ORDER BY dp.plan_id)
				FROM api_deployment_plans dp WHERE dp.api_deployment_id = d.id), '[]'::jsonb)
		FROM api_deployments d WHERE d.api_definition_id = $1 AND d.environment_id = $2`, api, env).
		Scan(&definition, &mode, &settings, &pairs)
	if err == pgx.ErrNoRows {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading the deployment: %w", err)
	}
	d := &DeploymentPlans{Mode: mode, Settings: settings}
	if err := json.Unmarshal(pairs, &d.Pairs); err != nil {
		return nil, nil, err
	}
	if d.Mode != model.AuthModePlans {
		d.Settings, d.Pairs = nil, nil
	}
	return definition, d, nil
}

// ClosedPlans reads api's closed plans among those asked about (all of
// them when none is given), in the publication in env when ctx runs in
// one. A closed plan serves nowhere and never opens again.
func (r *ApiDeploymentRepository) ClosedPlans(ctx context.Context, api, env uuid.UUID, among ...uuid.UUID) (map[uuid.UUID]bool, error) {
	var raw []byte
	var err error
	q := deploymentQuery(ctx, r.pool, env)
	if len(among) == 0 {
		err = q.QueryRow(ctx, `SELECT COALESCE(jsonb_agg(id), '[]'::jsonb)
			FROM plans WHERE api_definition_id = $1 AND status = 'closed'`, api).Scan(&raw)
	} else {
		ids := make([]string, len(among))
		for i, id := range among {
			ids[i] = id.String()
		}
		err = q.QueryRow(ctx, `SELECT COALESCE(jsonb_agg(id), '[]'::jsonb)
			FROM plans WHERE id = ANY($2::uuid[]) AND api_definition_id = $1 AND status = 'closed'`, api, ids).Scan(&raw)
	}
	if err != nil {
		return nil, fmt.Errorf("reading the closed plans: %w", err)
	}
	var ids []uuid.UUID
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil, err
	}
	closed := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		closed[id] = true
	}
	return closed, nil
}

// FreezePlanSettings makes the rest of the publication in env deploy
// settings (a promotion's or a rollback's) instead of the API's settings
// as they are; nil goes back to those.
func (r *ApiDeploymentRepository) FreezePlanSettings(ctx context.Context, env uuid.UUID, settings json.RawMessage) error {
	p := currentPublication(ctx, r.pool, env)
	if p == nil {
		return fmt.Errorf("settings are frozen in a publication")
	}
	_, err := p.tx.Exec(ctx, `SELECT set_config('fuseone.frozen_plan_settings', $1, true)`, string(settings))
	return err
}

// RecordFrozenDeploymentPlans records, in the publication in env, the
// plans api's deployment there serves as pairs says: a promotion's or a
// rollback's, never the latest revisions. A plan closed since stays closed.
// Pairs that stay are left as they are.
func (r *ApiDeploymentRepository) RecordFrozenDeploymentPlans(ctx context.Context, api, env uuid.UUID, pairs []PlanPair) error {
	p := currentPublication(ctx, r.pool, env)
	if p == nil {
		return fmt.Errorf("a deployment's plans are recorded in a publication")
	}
	raw, err := json.Marshal(pairs)
	if err != nil {
		return err
	}
	const kept = `SELECT f.plan_id, f.revision FROM jsonb_to_recordset($3::jsonb) AS f(plan_id UUID, revision INT)
		JOIN plans pl ON pl.id = f.plan_id AND pl.api_definition_id = $1 AND pl.status <> 'closed'`
	removed, err := changedPlans(ctx, p.tx, `DELETE FROM api_deployment_plans dp USING api_deployments d
		WHERE d.id = dp.api_deployment_id AND d.api_definition_id = $1 AND d.environment_id = $2
			AND (dp.plan_id, dp.revision) NOT IN (`+kept+`)
		RETURNING dp.plan_id`, api, env, raw)
	if err != nil {
		return err
	}
	added, err := changedPlans(ctx, p.tx, `INSERT INTO api_deployment_plans (api_deployment_id, plan_id, revision)
		SELECT d.id, k.plan_id, k.revision FROM api_deployments d, (`+kept+`) k
		WHERE d.api_definition_id = $1 AND d.environment_id = $2
		ORDER BY k.plan_id
		ON CONFLICT (api_deployment_id, plan_id) DO NOTHING
		RETURNING plan_id`, api, env, raw)
	if err != nil {
		return err
	}
	return advancePlanVersions(ctx, p.tx, append(removed, added...))
}

// recordSlot writes a promotion's slot: its mode, settings and plan revisions.
func recordSlot(ctx context.Context, tx pgx.Tx, id uuid.UUID, slot string, d *DeploymentPlans) error {
	column := map[string]string{"promoted": "promoted", "target_previous": "target_previous"}[slot]
	if column == "" {
		return fmt.Errorf("unknown slot %q", slot)
	}
	var mode *string
	var settings []byte
	if d != nil {
		mode = &d.Mode
		settings = d.Settings
	}
	if _, err := tx.Exec(ctx, `UPDATE promotion_requests SET `+column+`_auth_mode = $2, `+column+`_plan_settings = $3
		WHERE id = $1`, id, mode, settings); err != nil {
		return fmt.Errorf("recording the promotion's plans: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM promotion_plan_revisions WHERE promotion_request_id = $1 AND slot = $2`, id, slot); err != nil {
		return err
	}
	if d == nil {
		return nil
	}
	for _, pair := range d.Pairs {
		if _, err := tx.Exec(ctx, `INSERT INTO promotion_plan_revisions (promotion_request_id, slot, plan_id, revision)
			VALUES ($1, $2, $3, $4)`, id, slot, pair.Plan, pair.Revision); err != nil {
			return fmt.Errorf("recording the promotion's plans: %w", err)
		}
	}
	return nil
}

// CreateWithPlans inserts p with the plans it carries (nil: not known),
// in one transaction.
func (r *PromotionRequestRepository) CreateWithPlans(ctx context.Context, p *model.PromotionRequest, plans *DeploymentPlans) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := r.create(ctx, tx, p); err != nil {
			return err
		}
		return recordSlot(ctx, tx, p.ID, "promoted", plans)
	})
}

// RecordTargetPrevious records, in tx, the deployment's, what governed
// access in the target before the promotion (nil: it was not deployed).
func (r *PromotionRequestRepository) RecordTargetPrevious(ctx context.Context, tx pgx.Tx, id uuid.UUID, previous *DeploymentPlans) error {
	return recordSlot(ctx, tx, id, "target_previous", previous)
}

// SlotPlans reads a promotion's slot, nil when it was not recorded.
func (r *PromotionRequestRepository) SlotPlans(ctx context.Context, id uuid.UUID, slot string) (*DeploymentPlans, error) {
	column := map[string]string{"promoted": "promoted", "target_previous": "target_previous"}[slot]
	if column == "" {
		return nil, fmt.Errorf("unknown slot %q", slot)
	}
	var mode *string
	var settings, pairs []byte
	err := r.pool.QueryRow(ctx, `SELECT `+column+`_auth_mode, `+column+`_plan_settings,
			COALESCE((SELECT jsonb_agg(jsonb_build_object('plan_id', plan_id, 'revision', revision) ORDER BY plan_id)
				FROM promotion_plan_revisions WHERE promotion_request_id = $1 AND slot = $2), '[]'::jsonb)
		FROM promotion_requests WHERE id = $1`, id, slot).Scan(&mode, &settings, &pairs)
	if err != nil {
		return nil, fmt.Errorf("reading the promotion's plans: %w", err)
	}
	if mode == nil {
		return nil, nil
	}
	d := &DeploymentPlans{Mode: *mode, Settings: settings}
	if err := json.Unmarshal(pairs, &d.Pairs); err != nil {
		return nil, err
	}
	return d, nil
}
