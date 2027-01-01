// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// AdhesionKinds are the gateway resources the adhesion check reads: what a
// route of the API runs with, what could serve its paths, and the
// consumers bound to its service.
var AdhesionKinds = []string{"routes", "services", "plugin_configs", "global_rules", "platform_flows", "consumers"}

// AdhesionView is what the adhesion check reads of an API in an
// environment, inside the publication that deploys it.
type AdhesionView struct {
	// The environment's offline window was accepted by an operator.
	WindowAccepted bool
	// Legacy portal plans of the API, and its open legacy subscriptions.
	LegacyPortalPlans int
	OpenSubscriptions int
	// Published keyless plans of the API.
	PublishedKeyless int
	// The environment's resources of AdhesionKinds, by kind and id, as the
	// publication wrote them.
	Resources map[string]map[string]json.RawMessage
}

type adhesionQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func (r *ApiDeploymentRepository) publicationQuerier(ctx context.Context, env uuid.UUID) adhesionQuerier {
	if p := currentPublication(ctx, r.pool, env); p != nil {
		return p.tx
	}
	return r.pool
}

// LockAdhesion takes, in the publication in env, the locks that order an
// adhesion of api with the writers of its legacy dependencies: held until
// the publication ends.
func (r *ApiDeploymentRepository) LockAdhesion(ctx context.Context, api, env uuid.UUID) error {
	p := currentPublication(ctx, r.pool, env)
	if p == nil {
		return fmt.Errorf("an adhesion runs in a publication")
	}
	_, err := p.tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('plan-deps:' || $1::text, 0)),
		pg_advisory_xact_lock(hashtextextended('plan-deps-env:' || $2::text, 0))`, api, env)
	return err
}

// Adhered reports whether api adhered to plans in env.
func (r *ApiDeploymentRepository) Adhered(ctx context.Context, api, env uuid.UUID) (bool, error) {
	var ok bool
	err := r.publicationQuerier(ctx, env).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM api_plan_adhesions
		WHERE api_definition_id = $1 AND environment_id = $2)`, api, env).Scan(&ok)
	return ok, err
}

// AdhesionView reads what the adhesion check needs, in the publication in
// env when ctx runs in one.
func (r *ApiDeploymentRepository) AdhesionView(ctx context.Context, api, env uuid.UUID) (AdhesionView, error) {
	q := r.publicationQuerier(ctx, env)
	v := AdhesionView{Resources: map[string]map[string]json.RawMessage{}}
	err := q.QueryRow(ctx, `SELECT
		COALESCE((SELECT plans_offline_window_seconds IS NOT NULL AND plans_window_accepted_at IS NOT NULL
			FROM environments WHERE id = $2), FALSE),
		(SELECT COUNT(*) FROM api_plans WHERE api_definition_id = $1),
		(SELECT COUNT(*) FROM subscriptions WHERE api_definition_id = $1 AND status IN ('pending', 'active', 'suspended')),
		(SELECT COUNT(*) FROM plans WHERE api_definition_id = $1 AND security = 'keyless' AND status = 'published')`,
		api, env).Scan(&v.WindowAccepted, &v.LegacyPortalPlans, &v.OpenSubscriptions, &v.PublishedKeyless)
	if err != nil {
		return AdhesionView{}, fmt.Errorf("reading the adhesion state: %w", err)
	}
	rows, err := q.Query(ctx, `SELECT kind, resource_id, value FROM gateway_resources
		WHERE environment_id = $1 AND kind = ANY($2) ORDER BY kind, resource_id`, env, AdhesionKinds)
	if err != nil {
		return AdhesionView{}, fmt.Errorf("reading the environment's resources: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, id string
		var value json.RawMessage
		if err := rows.Scan(&kind, &id, &value); err != nil {
			return AdhesionView{}, err
		}
		if v.Resources[kind] == nil {
			v.Resources[kind] = map[string]json.RawMessage{}
		}
		v.Resources[kind][id] = value
	}
	return v, rows.Err()
}

// SetPlansMode switches the API's deployment in env to plans mode, then,
// when mark, records the adhesion: in that order, in the publication.
func (r *ApiDeploymentRepository) SetPlansMode(ctx context.Context, api, env uuid.UUID, mark bool, by *uuid.UUID, between func(context.Context) error) error {
	p := currentPublication(ctx, r.pool, env)
	if p == nil {
		return fmt.Errorf("plans mode is set in a publication")
	}
	tag, err := p.tx.Exec(ctx, `UPDATE api_deployments SET auth_mode = 'plans', updated_at = NOW()
		WHERE api_definition_id = $1 AND environment_id = $2 AND auth_mode <> 'plans'`, api, env)
	if err != nil {
		return fmt.Errorf("switching the deployment to plans mode: %w", err)
	}
	p.changed = p.changed || tag.RowsAffected() > 0
	if between != nil {
		if err := between(ctx); err != nil {
			return err
		}
	}
	if !mark {
		return nil
	}
	tag, err = p.tx.Exec(ctx, `INSERT INTO api_plan_adhesions (api_definition_id, environment_id, adhered_by)
		VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, api, env, by)
	if err != nil {
		return fmt.Errorf("recording the adhesion: %w", err)
	}
	p.changed = p.changed || tag.RowsAffected() > 0
	return nil
}
