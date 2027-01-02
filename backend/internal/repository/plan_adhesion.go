// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"errors"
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
	// The API: a route bound to it is one of its routes.
	API uuid.UUID
	// The environment's offline window was accepted by an operator.
	WindowAccepted bool
	// What gateway_resources holds of each bound route (its stub), by id;
	// Resources holds the route.
	Stubs map[string]json.RawMessage
	// Legacy portal plans of the API, and its open legacy subscriptions.
	LegacyPortalPlans int
	OpenSubscriptions int
	// Published keyless plans of the API.
	PublishedKeyless int
	// The environment's resources of AdhesionKinds, by kind and id, as the
	// publication wrote them.
	Resources map[string]map[string]json.RawMessage
}

// AdhesionQuerier is a transaction or the pool.
type AdhesionQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func (r *ApiDeploymentRepository) publicationQuerier(ctx context.Context, env uuid.UUID) AdhesionQuerier {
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
	return AdhesionViewIn(ctx, r.publicationQuerier(ctx, env), api, env)
}

// AdhesionViewIn reads what the adhesion check needs through q, a
// transaction or the pool.
func AdhesionViewIn(ctx context.Context, q AdhesionQuerier, api, env uuid.UUID) (AdhesionView, error) {
	views, err := AdhesionViewsIn(ctx, q, env, []uuid.UUID{api})
	if err != nil {
		return AdhesionView{}, err
	}
	return views[0], nil
}

// AdhesionViewsIn reads the views of apis in env through q: the
// environment's resources once, shared by the views, which are not to be
// changed; the state of each API in one query.
func AdhesionViewsIn(ctx context.Context, q AdhesionQuerier, env uuid.UUID, apis []uuid.UUID) ([]AdhesionView, error) {
	resources, stubs, err := adhesionResourcesIn(ctx, q, env)
	if err != nil {
		return nil, err
	}
	var accepted bool
	if err := q.QueryRow(ctx, `SELECT COALESCE((SELECT plans_offline_window_seconds IS NOT NULL
		AND plans_window_accepted_at IS NOT NULL FROM environments WHERE id = $1), FALSE)`, env).Scan(&accepted); err != nil {
		return nil, fmt.Errorf("reading the adhesion state: %w", err)
	}
	rows, err := q.Query(ctx, `SELECT a.id,
		(SELECT COUNT(*) FROM api_plans WHERE api_definition_id = a.id),
		(SELECT COUNT(*) FROM subscriptions WHERE api_definition_id = a.id AND status IN ('pending', 'active', 'suspended')),
		(SELECT COUNT(*) FROM plans WHERE api_definition_id = a.id AND security = 'keyless' AND status = 'published')
		FROM unnest($1::uuid[]) WITH ORDINALITY AS a(id, n) ORDER BY a.n`, apis)
	if err != nil {
		return nil, fmt.Errorf("reading the adhesion state: %w", err)
	}
	views, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (AdhesionView, error) {
		v := AdhesionView{WindowAccepted: accepted, Resources: resources, Stubs: stubs}
		return v, row.Scan(&v.API, &v.LegacyPortalPlans, &v.OpenSubscriptions, &v.PublishedKeyless)
	})
	if err != nil {
		return nil, fmt.Errorf("reading the adhesion state: %w", err)
	}
	return views, nil
}

// adhesionResourcesIn reads env's resources of AdhesionKinds, each bound
// route as its calls go, with the stubs gateway_resources holds for them.
func adhesionResourcesIn(ctx context.Context, q AdhesionQuerier, env uuid.UUID) (map[string]map[string]json.RawMessage, map[string]json.RawMessage, error) {
	resources := map[string]map[string]json.RawMessage{}
	rows, err := q.Query(ctx, `SELECT kind, resource_id, value FROM gateway_resources
		WHERE environment_id = $1 AND kind = ANY($2) ORDER BY kind, resource_id`, env, AdhesionKinds)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the environment's resources: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, id string
		var value json.RawMessage
		if err := rows.Scan(&kind, &id, &value); err != nil {
			return nil, nil, err
		}
		if resources[kind] == nil {
			resources[kind] = map[string]json.RawMessage{}
		}
		resources[kind][id] = value
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows.Close()
	// A bound route is checked as its calls go: the route, not its stub.
	// A route a publication has just written in place of its stub is
	// checked as written: it is what will be bound.
	rows, err = q.Query(ctx, `SELECT resource_id, value FROM plan_bound_routes WHERE environment_id = $1
		ORDER BY resource_id`, env)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the environment's bound routes: %w", err)
	}
	defer rows.Close()
	var stubs map[string]json.RawMessage
	for rows.Next() {
		var id string
		var value json.RawMessage
		if err := rows.Scan(&id, &value); err != nil {
			return nil, nil, err
		}
		if stub, ok := resources["routes"][id]; ok && isPlanStub(stub) {
			if stubs == nil {
				stubs = map[string]json.RawMessage{}
			}
			stubs[id] = stub
			resources["routes"][id] = value
		}
	}
	return resources, stubs, rows.Err()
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

// AdheredAPI is an API that adhered in an environment, with the service of
// its deployment there.
type AdheredAPI struct {
	API       uuid.UUID
	ServiceID string
}

// AdheredAPIsIn lists the APIs that adhered in env, through q.
func AdheredAPIsIn(ctx context.Context, q AdhesionQuerier, env uuid.UUID) ([]AdheredAPI, error) {
	rows, err := q.Query(ctx, `SELECT a.api_definition_id, COALESCE(d.service_id, '') FROM api_plan_adhesions a
		LEFT JOIN api_deployments d ON d.api_definition_id = a.api_definition_id AND d.environment_id = a.environment_id
		WHERE a.environment_id = $1 ORDER BY a.api_definition_id`, env)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (AdheredAPI, error) {
		var a AdheredAPI
		return a, row.Scan(&a.API, &a.ServiceID)
	})
}

// BindRoutes binds routes, in the publication in env, to the API's
// deployment there (its id and revision, as recorded): the route, with its
// binding, goes to plan_bound_routes, for the streams that enforce plans;
// gateway_resources keeps its stub (PlanStub), for every other reader.
func (r *ApiDeploymentRepository) BindRoutes(ctx context.Context, api, env uuid.UUID, routes []string) error {
	p := currentPublication(ctx, r.pool, env)
	if p == nil {
		return fmt.Errorf("routes are bound in a publication")
	}
	var binding json.RawMessage
	if err := p.tx.QueryRow(ctx, `SELECT jsonb_build_object('api_id', api_definition_id, 'deployment_id', id,
			'deployment_revision', revision) FROM api_deployments WHERE api_definition_id = $1 AND environment_id = $2`,
		api, env).Scan(&binding); err != nil {
		return fmt.Errorf("reading the deployment to bind its routes: %w", err)
	}
	rows, err := p.tx.Query(ctx, `SELECT g.resource_id, g.value, b.value, s.value FROM gateway_resources g
		LEFT JOIN plan_bound_routes b ON b.environment_id = g.environment_id AND b.kind = g.kind AND b.resource_id = g.resource_id
		LEFT JOIN gateway_resources s ON s.environment_id = g.environment_id AND s.kind = 'services'
			AND s.resource_id = g.value->>'service_id'
		WHERE g.environment_id = $1 AND g.kind = 'routes' AND g.resource_id = ANY($2)
		ORDER BY g.resource_id FOR UPDATE OF g`, env, routes)
	if err != nil {
		return fmt.Errorf("reading the routes to bind: %w", err)
	}
	type bound struct {
		id               string
		stored, previous json.RawMessage
		service          json.RawMessage
	}
	var list []bound
	for rows.Next() {
		var b bound
		if err := rows.Scan(&b.id, &b.stored, &b.previous, &b.service); err != nil {
			rows.Close()
			return err
		}
		list = append(list, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, b := range list {
		// A route this publication did not write again is still its stub:
		// the route is the one stored apart, with the service it names.
		source, service := b.stored, b.service
		if b.previous != nil && isPlanStub(b.stored) {
			source, service = b.previous, nil
			err := p.tx.QueryRow(ctx, `SELECT value FROM gateway_resources WHERE environment_id = $1
				AND kind = 'services' AND resource_id = $2::jsonb->>'service_id'`, env, string(source)).Scan(&service)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		real, err := withBinding(source, binding)
		if err != nil {
			return fmt.Errorf("route %s: %w", b.id, err)
		}
		stub, err := PlanStub(real, service)
		if err != nil {
			return fmt.Errorf("route %s: %w", b.id, err)
		}
		tag, err := p.tx.Exec(ctx, `INSERT INTO plan_bound_routes (environment_id, resource_id, value, revision)
			VALUES ($1, $2, $3, $4) ON CONFLICT (environment_id, kind, resource_id) DO UPDATE
			SET value = EXCLUDED.value, revision = EXCLUDED.revision WHERE plan_bound_routes.value IS DISTINCT FROM EXCLUDED.value`,
			env, b.id, real, p.next)
		if err != nil {
			return fmt.Errorf("storing bound route %s: %w", b.id, err)
		}
		p.changed = p.changed || tag.RowsAffected() > 0
		tag, err = p.tx.Exec(ctx, `UPDATE gateway_resources SET value = $3, revision = $4, updated_at = NOW()
			WHERE environment_id = $1 AND kind = 'routes' AND resource_id = $2 AND value IS DISTINCT FROM $3::jsonb`,
			env, b.id, stub, p.next)
		if err != nil {
			return fmt.Errorf("storing the stub of route %s: %w", b.id, err)
		}
		p.changed = p.changed || tag.RowsAffected() > 0
	}
	return nil
}
