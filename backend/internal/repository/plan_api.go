// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/model"
)

// ListApplications reads every application, by slug.
func (r *PlanRepository) ListApplications(ctx context.Context) ([]model.Application, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+applicationColumns+`
		FROM applications a LEFT JOIN users u ON u.id = a.owner_id ORDER BY a.slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Application{}
	for rows.Next() {
		a, err := scanApplication(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// GetApplicationBySlug reads the application a slug names; lock takes its row (FOR UPDATE OF a).
func (r *PlanRepository) GetApplicationBySlug(ctx context.Context, q PlanQuerier, slug, lock string) (*model.Application, error) {
	return scanApplication(q.QueryRow(ctx, `SELECT `+applicationColumns+`
		FROM applications a LEFT JOIN users u ON u.id = a.owner_id WHERE a.slug = $1 `+lock, slug))
}

// GetPlanBySlug reads the plan of an API a slug names.
func (r *PlanRepository) GetPlanBySlug(ctx context.Context, q PlanQuerier, api uuid.UUID, slug, lock string) (*model.Plan, error) {
	return scanPlan(q.QueryRow(ctx, `SELECT `+planColumns+` FROM plans
		WHERE api_definition_id = $1 AND slug = $2 `+lock, api, slug))
}

// AccessOwner names what open access is counted of.
type AccessOwner string

const (
	AccessOfPlan        AccessOwner = "plan_id"
	AccessOfApplication AccessOwner = "application_id"
)

// OpenAccess counts the open subscriptions (pending, accepted or paused)
// of a plan or an application, and their keys not revoked.
func (r *PlanRepository) OpenAccess(ctx context.Context, q PlanQuerier, of AccessOwner, id uuid.UUID) (subscriptions, keys int, err error) {
	col := string(of)
	if of != AccessOfPlan && of != AccessOfApplication && of != AccessOfSubscription {
		col = string(AccessOfPlan)
	}
	err = q.QueryRow(ctx, `SELECT
		(SELECT COUNT(*) FROM plan_subscriptions WHERE `+col+` = $1 AND status IN ('pending', 'accepted', 'paused')),
		(SELECT COUNT(*) FROM plan_keys k JOIN plan_subscriptions s ON s.id = k.subscription_id
			WHERE s.`+col+` = $1 AND k.revoked_at IS NULL)`, id).Scan(&subscriptions, &keys)
	return subscriptions, keys, err
}

// AccessOfSubscription counts the access of one subscription.
const AccessOfSubscription AccessOwner = "id"

// SubscriptionFilter narrows a listing of one environment's subscriptions.
type SubscriptionFilter struct {
	Environment            uuid.UUID
	API, Plan, Application *uuid.UUID
	Status                 string
}

// ListSubscriptions reads an environment's subscriptions, newest first.
func (r *PlanRepository) ListSubscriptions(ctx context.Context, f SubscriptionFilter) ([]model.PlanSubscription, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+planSubscriptionColumns+` FROM plan_subscriptions
		WHERE environment_id = $1
			AND ($2::uuid IS NULL OR api_definition_id = $2)
			AND ($3::uuid IS NULL OR plan_id = $3)
			AND ($4::uuid IS NULL OR application_id = $4)
			AND ($5 = '' OR status = $5)
		ORDER BY created_at DESC, id`, f.Environment, f.API, f.Plan, f.Application, f.Status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.PlanSubscription{}
	for rows.Next() {
		s, err := scanPlanSubscription(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}
