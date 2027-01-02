// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/model"
)

// PlanRepository keeps plans, applications, plan subscriptions and their
// keys (000069). The database holds the invariants; this maps its refusals.
//
// Lock order, for every writer: environment revision (a deployment), plan,
// subscription, key, and last the access generations, which statement
// triggers take in environment id order.
type PlanRepository struct {
	pool *pgxpool.Pool
	// lockWait bounds how long a projection waits for its environment's
	// locks (DefaultProjectionLockWait unless set).
	lockWait time.Duration
}

// DefaultProjectionLockWait is how long a projection waits for the locks
// of its environment before giving up with ErrProjectionBusy: the
// projector then goes on to the next environment.
const DefaultProjectionLockWait = 2 * time.Second

// SetProjectionLockWait sets how long a projection waits for its
// environment's locks.
func (r *PlanRepository) SetProjectionLockWait(d time.Duration) { r.lockWait = d }

func NewPlanRepository(pool *pgxpool.Pool) *PlanRepository {
	return &PlanRepository{pool: pool, lockWait: DefaultProjectionLockWait}
}

var (
	ErrPlanNotFound = errors.New("not found")
	// ErrPlanVersion: the If-Match given is not the current version.
	ErrPlanVersion = errors.New("version mismatch")
)

// PlanConflictError is a uniqueness refusal: a slug taken, or an open
// subscription already there.
type PlanConflictError struct{ Constraint string }

func (e *PlanConflictError) Error() string {
	switch e.Constraint {
	case "plan_subscriptions_open_key":
		return "this application already has an open subscription to this API in this environment"
	case "applications_slug_key":
		return "an application has this slug"
	case "plans_api_slug_key":
		return "a plan of this API has this slug"
	case "plans_one_keyless_key":
		return "this API already has a published keyless plan"
	}
	return "conflict: " + e.Constraint
}

// PlanStateError is a refusal of the state machine or of an invariant.
type PlanStateError struct {
	Constraint string
	Message    string
}

func (e *PlanStateError) Error() string { return e.Message }

// PlanError maps a database refusal of 000069 to a typed error.
func PlanError(err error) error {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return err
	}
	if planSnapshotRefusal(err) {
		return ErrPlanSnapshotTooLarge
	}
	switch pg.Code {
	case "23505":
		return &PlanConflictError{Constraint: pg.ConstraintName}
	case "23514", "23001", "23503":
		if pg.ConstraintName != "" {
			return &PlanStateError{Constraint: pg.ConstraintName, Message: pg.Message}
		}
	}
	return err
}

// LockSubscriptionEnvironment takes the environment a subscription is
// requested for (FOR KEY SHARE, as the subscription's reference would),
// before the plan: an environment's removal takes the environment first,
// then the plans it serves. One removed is refused as the reference is.
func (r *PlanRepository) LockSubscriptionEnvironment(ctx context.Context, tx pgx.Tx, env uuid.UUID) error {
	var found bool
	err := tx.QueryRow(ctx, `SELECT true FROM environments WHERE id = $1 FOR KEY SHARE`, env).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return &PlanStateError{Constraint: "plan_subscriptions_environment_id_fkey", Message: "the environment does not exist"}
	}
	return err
}

// PlanQuerier runs a statement in a pool or in a transaction.
type PlanQuerier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (r *PlanRepository) Pool() PlanQuerier { return r.pool }

// Tx runs fn in a read-committed transaction, again on a deadlock or a
// serialization failure, and maps the database's refusals.
func (r *PlanRepository) Tx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		err = r.tx(ctx, fn)
		var pg *pgconn.PgError
		if errors.As(err, &pg) && (pg.Code == "40P01" || pg.Code == "40001") {
			continue
		}
		break
	}
	return PlanError(err)
}

func (r *PlanRepository) tx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// versioned turns an UPDATE … WHERE id AND version that touched nothing
// into ErrPlanNotFound or ErrPlanVersion.
func versioned(ctx context.Context, q PlanQuerier, table string, id uuid.UUID, tag pgconn.CommandTag) error {
	if tag.RowsAffected() > 0 {
		return nil
	}
	var exists bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE id = $1)`, id).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrPlanNotFound
	}
	return ErrPlanVersion
}

func noRows(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPlanNotFound
	}
	return err
}

// An update guarded by both version and value can legitimately affect no
// rows. Check the version even for a repeat of the stored value.
func unchangedVersion(ctx context.Context, tx pgx.Tx, table string, id uuid.UUID, want int64) error {
	var got int64
	if err := tx.QueryRow(ctx, "SELECT version FROM "+table+" WHERE id=$1 FOR UPDATE", id).Scan(&got); err != nil {
		return noRows(err)
	}
	if got != want {
		return ErrPlanVersion
	}
	return nil
}

// ---- applications

const applicationColumns = `a.id, a.slug, a.name, a.description, a.owner_id, COALESCE(u.kind, ''), a.status,
	a.version, a.created_at, a.updated_at, a.archived_at`

func scanApplication(row pgx.Row) (*model.Application, error) {
	var a model.Application
	err := row.Scan(&a.ID, &a.Slug, &a.Name, &a.Description, &a.OwnerID, &a.OwnerKind, &a.Status,
		&a.Version, &a.CreatedAt, &a.UpdatedAt, &a.ArchivedAt)
	if err != nil {
		return nil, noRows(err)
	}
	return &a, nil
}

func (r *PlanRepository) GetApplication(ctx context.Context, q PlanQuerier, id uuid.UUID) (*model.Application, error) {
	return scanApplication(q.QueryRow(ctx, `SELECT `+applicationColumns+`
		FROM applications a LEFT JOIN users u ON u.id = a.owner_id WHERE a.id = $1`, id))
}

func (r *PlanRepository) InsertApplication(ctx context.Context, tx pgx.Tx, slug, name, description string,
	owner, createdBy uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `INSERT INTO applications (slug, name, description, owner_id, created_by)
		VALUES ($1, $2, $3, $4, NULLIF($5, '00000000-0000-0000-0000-000000000000'::uuid)) RETURNING id`,
		slug, name, description, owner, createdBy).Scan(&id)
	return id, err
}

func (r *PlanRepository) UpdateApplication(ctx context.Context, tx pgx.Tx, id uuid.UUID, version int64,
	name, description string) error {
	tag, err := tx.Exec(ctx, `UPDATE applications SET name = $3, description = $4, version = version + 1,
		updated_at = NOW() WHERE id = $1 AND version = $2 AND (name, description) IS DISTINCT FROM ($3::text, $4::text)`, id, version, name, description)
	if err == nil && tag.RowsAffected() == 0 {
		return unchangedVersion(ctx, tx, "applications", id, version)
	}
	if err != nil {
		return err
	}
	return versioned(ctx, tx, "applications", id, tag)
}

func (r *PlanRepository) ArchiveApplication(ctx context.Context, tx pgx.Tx, id uuid.UUID, version int64) error {
	tag, err := tx.Exec(ctx, `UPDATE applications SET status = 'archived', version = version + 1, updated_at = NOW()
		WHERE id = $1 AND version = $2`, id, version)
	if err != nil {
		return err
	}
	return versioned(ctx, tx, "applications", id, tag)
}

// ---- plans

const planColumns = `id, api_definition_id, slug, security, status, validation, name, description,
	characteristics, position, draft, latest_revision, version, offer_version, created_at, updated_at, closed_at`

func scanPlan(row pgx.Row) (*model.Plan, error) {
	var p model.Plan
	var characteristics []byte
	err := row.Scan(&p.ID, &p.APIDefinitionID, &p.Slug, &p.Security, &p.Status, &p.Validation, &p.Name,
		&p.Description, &characteristics, &p.Position, &p.Draft, &p.LatestRevision, &p.Version,
		&p.OfferVersion, &p.CreatedAt, &p.UpdatedAt, &p.ClosedAt)
	if err != nil {
		return nil, noRows(err)
	}
	if err := json.Unmarshal(characteristics, &p.Characteristics); err != nil {
		return nil, err
	}
	return &p, nil
}

// GetPlan reads a plan; with lock, FOR UPDATE, or FOR SHARE when share.
func (r *PlanRepository) GetPlan(ctx context.Context, q PlanQuerier, id uuid.UUID, lock string) (*model.Plan, error) {
	return scanPlan(q.QueryRow(ctx, `SELECT `+planColumns+` FROM plans WHERE id = $1 `+lock, id))
}

func (r *PlanRepository) ListPlans(ctx context.Context, api uuid.UUID) ([]model.Plan, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+planColumns+` FROM plans WHERE api_definition_id = $1
		ORDER BY position, slug`, api)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Plan
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// servedColumn is, for a plan read from plans, the environments whose
// deployment in plans mode serves it, with the revision each serves; none
// once it is closed. Read in the statement that reads the plan, it goes
// with the plan's version: a change of it advances the version (see
// advancePlanVersions). It starts from the plan's API, so that it reads that
// API's deployments and their pairs by index, not the pairs of every API.
const servedColumn = `(SELECT COALESCE(jsonb_agg(jsonb_build_object('environment_id', d.environment_id,
		'revision', dp.revision) ORDER BY d.environment_id), '[]'::jsonb)
	FROM api_deployment_plans dp JOIN api_deployments d ON d.id = dp.api_deployment_id
	WHERE dp.plan_id = plans.id AND d.api_definition_id = plans.api_definition_id
		AND d.auth_mode = 'plans' AND plans.status <> 'closed')`

func scanServedPlan(row pgx.Row) (*model.Plan, error) {
	var p model.Plan
	var characteristics, served []byte
	err := row.Scan(&p.ID, &p.APIDefinitionID, &p.Slug, &p.Security, &p.Status, &p.Validation, &p.Name,
		&p.Description, &characteristics, &p.Position, &p.Draft, &p.LatestRevision, &p.Version,
		&p.OfferVersion, &p.CreatedAt, &p.UpdatedAt, &p.ClosedAt, &served)
	if err != nil {
		return nil, noRows(err)
	}
	if err := json.Unmarshal(characteristics, &p.Characteristics); err != nil {
		return nil, err
	}
	deployments := []model.PlanDeployment{}
	if err := json.Unmarshal(served, &deployments); err != nil {
		return nil, err
	}
	p.Deployments = &deployments
	return &p, nil
}

// GetServedPlan reads a plan with where it is served, in one statement.
func (r *PlanRepository) GetServedPlan(ctx context.Context, id uuid.UUID) (*model.Plan, error) {
	return scanServedPlan(r.pool.QueryRow(ctx, `SELECT `+planColumns+`, `+servedColumn+` FROM plans WHERE id = $1`, id))
}

// ListServedPlans reads an API's plans with where each is served, in one statement.
func (r *PlanRepository) ListServedPlans(ctx context.Context, api uuid.UUID) ([]model.Plan, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+planColumns+`, `+servedColumn+` FROM plans
		WHERE api_definition_id = $1 ORDER BY position, slug`, api)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Plan{}
	for rows.Next() {
		p, err := scanServedPlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// PlanInsert is a new plan, staging.
type PlanInsert struct {
	API             uuid.UUID
	Slug, Security  string
	Validation      string
	Name            string
	Description     string
	Characteristics []string
	Position        int
	Draft           []byte
	CreatedBy       uuid.UUID
}

func (r *PlanRepository) InsertPlan(ctx context.Context, tx pgx.Tx, in PlanInsert) (uuid.UUID, error) {
	ch, err := json.Marshal(in.Characteristics)
	if err != nil {
		return uuid.Nil, err
	}
	var id uuid.UUID
	err = tx.QueryRow(ctx, `INSERT INTO plans (api_definition_id, slug, security, validation, name, description,
			characteristics, position, draft, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10, '00000000-0000-0000-0000-000000000000'::uuid))
		RETURNING id`,
		in.API, in.Slug, in.Security, in.Validation, in.Name, in.Description, ch, in.Position, in.Draft,
		in.CreatedBy).Scan(&id)
	return id, err
}

// PlanOffer is the text and presentation of a plan: no rule.
type PlanOffer struct {
	Name, Description string
	Characteristics   []string
	Position          int
	Validation        string
}

func (r *PlanRepository) UpdateOffer(ctx context.Context, tx pgx.Tx, id uuid.UUID, version int64, o PlanOffer) error {
	ch, err := json.Marshal(o.Characteristics)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE plans SET name = $3, description = $4, characteristics = $5, position = $6,
		validation = $7, version = version + 1, offer_version = offer_version + 1, updated_at = NOW()
		WHERE id = $1 AND version = $2`, id, version, o.Name, o.Description, ch, o.Position, o.Validation)
	if err != nil {
		return err
	}
	return versioned(ctx, tx, "plans", id, tag)
}

func (r *PlanRepository) UpdateDraft(ctx context.Context, tx pgx.Tx, id uuid.UUID, version int64, draft []byte) error {
	tag, err := tx.Exec(ctx, `UPDATE plans SET draft = $3, version = version + 1, updated_at = NOW()
		WHERE id = $1 AND version = $2 AND draft IS DISTINCT FROM $3::jsonb`, id, version, draft)
	if err == nil && tag.RowsAffected() == 0 {
		return unchangedVersion(ctx, tx, "plans", id, version)
	}
	if err != nil {
		return err
	}
	return versioned(ctx, tx, "plans", id, tag)
}

func (r *PlanRepository) SetPlanStatus(ctx context.Context, tx pgx.Tx, id uuid.UUID, version int64, status string) error {
	tag, err := tx.Exec(ctx, `UPDATE plans SET status = $3, version = version + 1, updated_at = NOW()
		WHERE id = $1 AND version = $2`, id, version, status)
	if err != nil {
		return err
	}
	return versioned(ctx, tx, "plans", id, tag)
}

func (r *PlanRepository) DeletePlan(ctx context.Context, tx pgx.Tx, id uuid.UUID, version int64) error {
	tag, err := tx.Exec(ctx, `DELETE FROM plans WHERE id = $1 AND version = $2`, id, version)
	if err != nil {
		return err
	}
	return versioned(ctx, tx, "plans", id, tag)
}

func (r *PlanRepository) GetRevision(ctx context.Context, q PlanQuerier, plan uuid.UUID, revision int) (*model.PlanRevision, error) {
	var rev model.PlanRevision
	err := q.QueryRow(ctx, `SELECT plan_id, revision, security, body, body_hash, created_at
		FROM plan_revisions WHERE plan_id = $1 AND revision = $2`, plan, revision).
		Scan(&rev.PlanID, &rev.Revision, &rev.Security, &rev.Body, &rev.BodyHash, &rev.CreatedAt)
	if err != nil {
		return nil, noRows(err)
	}
	return &rev, nil
}

func (r *PlanRepository) InsertRevision(ctx context.Context, tx pgx.Tx, p *model.Plan, body []byte, hash string,
	by uuid.UUID) (int, error) {
	next := 1
	if p.LatestRevision != nil {
		next = *p.LatestRevision + 1
	}
	_, err := tx.Exec(ctx, `INSERT INTO plan_revisions (plan_id, revision, security, body, body_hash, created_by)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, '00000000-0000-0000-0000-000000000000'::uuid))`,
		p.ID, next, p.Security, body, hash, by)
	return next, err
}

// ---- API settings

func (r *PlanRepository) GetAPISettings(ctx context.Context, q PlanQuerier, api uuid.UUID) (*model.APIPlanSettings, error) {
	var s model.APIPlanSettings
	err := q.QueryRow(ctx, `SELECT api_definition_id, key_header, upstream_authorization, filter, version
		FROM api_plan_settings WHERE api_definition_id = $1`, api).
		Scan(&s.APIDefinitionID, &s.KeyHeader, &s.UpstreamAuthorization, &s.Filter, &s.Version)
	if err != nil {
		return nil, noRows(err)
	}
	return &s, nil
}

// PutAPISettings writes the settings: version 0 creates them.
func (r *PlanRepository) PutAPISettings(ctx context.Context, tx pgx.Tx, s model.APIPlanSettings, by uuid.UUID) error {
	if s.Version == 0 {
		tag, err := tx.Exec(ctx, `INSERT INTO api_plan_settings (api_definition_id, key_header, upstream_authorization,
				filter, updated_by)
			VALUES ($1, $2, $3, $4, NULLIF($5, '00000000-0000-0000-0000-000000000000'::uuid))
			ON CONFLICT (api_definition_id) DO NOTHING`,
			s.APIDefinitionID, s.KeyHeader, s.UpstreamAuthorization, nullJSON(s.Filter), by)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrPlanVersion
		}
		return nil
	}
	tag, err := tx.Exec(ctx, `UPDATE api_plan_settings SET key_header = $3, upstream_authorization = $4, filter = $5,
			version = version + 1, updated_by = NULLIF($6, '00000000-0000-0000-0000-000000000000'::uuid), updated_at = NOW()
		WHERE api_definition_id = $1 AND version = $2
          AND (key_header, upstream_authorization, filter) IS DISTINCT FROM ($3::text,$4::text,$5::jsonb)`,
		s.APIDefinitionID, s.Version, s.KeyHeader, s.UpstreamAuthorization, nullJSON(s.Filter), by)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		var current int64
		err := tx.QueryRow(ctx, "SELECT version FROM api_plan_settings WHERE api_definition_id=$1 FOR UPDATE", s.APIDefinitionID).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && current != s.Version) {
			return ErrPlanVersion
		}
		return err
	}
	return nil
}

func nullJSON(b json.RawMessage) any {
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	return []byte(b)
}

// ---- subscriptions

const planSubscriptionColumns = `id, api_definition_id, plan_id, application_id, environment_id, status, starts_at, ends_at,
	request_comment, decided_at, closed_at, close_reason, version, created_at, updated_at`

func scanPlanSubscription(row pgx.Row) (*model.PlanSubscription, error) {
	var s model.PlanSubscription
	err := row.Scan(&s.ID, &s.APIDefinitionID, &s.PlanID, &s.ApplicationID, &s.EnvironmentID, &s.Status,
		&s.StartsAt, &s.EndsAt, &s.RequestComment, &s.DecidedAt, &s.ClosedAt, &s.CloseReason, &s.Version,
		&s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		return nil, noRows(err)
	}
	return &s, nil
}

func (r *PlanRepository) GetSubscription(ctx context.Context, q PlanQuerier, id uuid.UUID, lock string) (*model.PlanSubscription, error) {
	return scanPlanSubscription(q.QueryRow(ctx, `SELECT `+planSubscriptionColumns+` FROM plan_subscriptions WHERE id = $1 `+lock, id))
}

// SubscriptionInsert is a new subscription; Status is pending or accepted.
type SubscriptionInsert struct {
	Plan             *model.Plan
	Application, Env uuid.UUID
	Status           string
	StartsAt, EndsAt *time.Time
	Comment          string
	By               uuid.UUID
}

func (r *PlanRepository) InsertSubscription(ctx context.Context, tx pgx.Tx, in SubscriptionInsert) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `INSERT INTO plan_subscriptions (api_definition_id, plan_id, application_id, environment_id,
			status, starts_at, ends_at, request_comment, requested_by, decided_by, decided_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, '00000000-0000-0000-0000-000000000000'::uuid),
			CASE WHEN $5 = 'accepted' THEN NULLIF($9, '00000000-0000-0000-0000-000000000000'::uuid) END,
			CASE WHEN $5 = 'accepted' THEN NOW() END)
		RETURNING id`,
		in.Plan.APIDefinitionID, in.Plan.ID, in.Application, in.Env, in.Status, in.StartsAt, in.EndsAt,
		in.Comment, in.By).Scan(&id)
	return id, err
}

// SetSubscriptionStatus moves a subscription; decided marks who approved or rejected it.
func (r *PlanRepository) SetSubscriptionStatus(ctx context.Context, tx pgx.Tx, id uuid.UUID, version int64,
	status, reason string, decided bool, by uuid.UUID) error {
	tag, err := tx.Exec(ctx, `UPDATE plan_subscriptions SET status = $3,
			close_reason = CASE WHEN $3 IN ('rejected', 'closed') THEN NULLIF($4, '') ELSE close_reason END,
			decided_by = CASE WHEN $5 THEN NULLIF($6, '00000000-0000-0000-0000-000000000000'::uuid) ELSE decided_by END,
			decided_at = CASE WHEN $5 THEN NOW() ELSE decided_at END,
			version = version + 1, updated_at = NOW()
		WHERE id = $1 AND version = $2`, id, version, status, reason, decided, by)
	if err != nil {
		return err
	}
	return versioned(ctx, tx, "plan_subscriptions", id, tag)
}

func (r *PlanRepository) TouchSubscription(ctx context.Context, tx pgx.Tx, id uuid.UUID) (int64, error) {
	var v int64
	err := tx.QueryRow(ctx, `UPDATE plan_subscriptions SET version = version + 1, updated_at = NOW()
		WHERE id = $1 RETURNING version`, id).Scan(&v)
	return v, err
}

// ---- keys

const planKeyColumns = `id, subscription_id, hint, created_at, expires_at, grace_until, replaced_by, revoked_at, revoked_reason`

func scanPlanKey(row pgx.Row) (*model.PlanKey, error) {
	var k model.PlanKey
	err := row.Scan(&k.ID, &k.SubscriptionID, &k.Hint, &k.CreatedAt, &k.ExpiresAt, &k.GraceUntil, &k.ReplacedBy,
		&k.RevokedAt, &k.RevokedReason)
	if err != nil {
		return nil, noRows(err)
	}
	return &k, nil
}

func (r *PlanRepository) ListKeys(ctx context.Context, q PlanQuerier, sub uuid.UUID) ([]model.PlanKey, error) {
	rows, err := q.Query(ctx, `SELECT `+planKeyColumns+` FROM plan_keys WHERE subscription_id = $1 ORDER BY created_at, id`, sub)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.PlanKey
	for rows.Next() {
		k, err := scanPlanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *k)
	}
	return out, rows.Err()
}

func (r *PlanRepository) GetKey(ctx context.Context, q PlanQuerier, id uuid.UUID) (*model.PlanKey, error) {
	return scanPlanKey(q.QueryRow(ctx, `SELECT `+planKeyColumns+` FROM plan_keys WHERE id = $1`, id))
}

func (r *PlanRepository) InsertKey(ctx context.Context, tx pgx.Tx, sub uuid.UUID, verifier, hint string,
	expires *time.Time, by uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `INSERT INTO plan_keys (subscription_id, verifier, hint, expires_at, created_by)
		VALUES ($1, $2, $3, $4, NULLIF($5, '00000000-0000-0000-0000-000000000000'::uuid)) RETURNING id`,
		sub, verifier, hint, expires, by).Scan(&id)
	return id, err
}

// ReplaceKeys ends the subscription's other unrevoked keys at graceUntil, or
// earlier if their grace already ends earlier: a later rotation never
// lengthens an earlier one.
func (r *PlanRepository) ReplaceKeys(ctx context.Context, tx pgx.Tx, sub, replacement uuid.UUID, graceUntil time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE plan_keys SET
			replaced_by = COALESCE(replaced_by, $2),
			grace_until = LEAST(COALESCE(grace_until, $3), $3)
		WHERE subscription_id = $1 AND id <> $2 AND revoked_at IS NULL`, sub, replacement, graceUntil)
	return err
}

func (r *PlanRepository) RevokeKey(ctx context.Context, tx pgx.Tx, id uuid.UUID, reason string, by uuid.UUID) (bool, error) {
	tag, err := tx.Exec(ctx, `UPDATE plan_keys SET revoked_at = NOW(), revoked_reason = $2,
		revoked_by = NULLIF($3, '00000000-0000-0000-0000-000000000000'::uuid)
		WHERE id = $1 AND revoked_at IS NULL`, id, reason, by)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// ---- environments

// AcceptOfflineWindow records that an operator accepted how long a gateway
// may admit calls of adhering APIs on what it last confirmed.
func (r *PlanRepository) AcceptOfflineWindow(ctx context.Context, env uuid.UUID, seconds int, by uuid.UUID) error {
	tag, err := r.pool.Exec(ctx, `UPDATE environments SET plans_offline_window_seconds = $2,
		plans_window_accepted_by = NULLIF($3, '00000000-0000-0000-0000-000000000000'::uuid),
		plans_window_accepted_at = NOW(), updated_at = NOW() WHERE id = $1`, env, seconds, by)
	if err != nil {
		return PlanError(err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: environment %s", ErrPlanNotFound, env)
	}
	return nil
}

// AccessGeneration is an environment's desired and materialized generations.
func (r *PlanRepository) AccessGeneration(ctx context.Context, env uuid.UUID) (desired, materialized int64, err error) {
	err = r.pool.QueryRow(ctx, `SELECT COALESCE(MAX(desired), 0), COALESCE(MAX(materialized), 0)
		FROM plan_access_generations WHERE environment_id = $1`, env).Scan(&desired, &materialized)
	return
}
