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
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/api-gateway/internal/model"
)

// EventApiRepository handles database operations for event_apis.
type EventApiRepository struct {
	pool *pgxpool.Pool
}

// NewEventApiRepository creates a new EventApiRepository.
func NewEventApiRepository(pool *pgxpool.Pool) *EventApiRepository {
	return &EventApiRepository{pool: pool}
}

// ErrEventApiSlugDeployed: the slug of an Event API changes only while it
// is deployed nowhere, since its routes map it to the Event Gateway's topic.
var ErrEventApiSlugDeployed = errors.New("the slug cannot change while the Event API is deployed: remove its deployments first")

const eventApiColumns = `id, name, description, slug, kafka_connection_id, topic_name,
	rest_produce, rest_consume, sse_enabled, websocket_enabled, webhook_enabled,
	websocket_publish, websocket_allowed_origins,
	context_path, plugins, consumer_group_prefix, auto_offset_reset,
	schema_validation, status, created_by, created_at, updated_at`

func scanEventApi(row pgx.Row, ea *model.EventApi) error {
	return row.Scan(
		&ea.ID, &ea.Name, &ea.Description, &ea.Slug, &ea.KafkaConnectionID, &ea.TopicName,
		&ea.RestProduce, &ea.RestConsume, &ea.SSEEnabled, &ea.WebsocketEnabled, &ea.WebhookEnabled,
		&ea.WebsocketPublish, &ea.WebsocketAllowedOrigins,
		&ea.ContextPath, &ea.Plugins, &ea.ConsumerGroupPrefix, &ea.AutoOffsetReset,
		&ea.SchemaValidation, &ea.Status, &ea.CreatedBy, &ea.CreatedAt, &ea.UpdatedAt,
	)
}

func (r *EventApiRepository) Create(ctx context.Context, ea *model.EventApi) error {
	query := `INSERT INTO event_apis (name, description, slug, kafka_connection_id, topic_name,
		rest_produce, rest_consume, sse_enabled, websocket_enabled, webhook_enabled,
		context_path, plugins, consumer_group_prefix, auto_offset_reset, schema_validation, status, created_by,
		websocket_publish, websocket_allowed_origins)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, 'draft', $16, $17, $18)
		RETURNING id, status, created_at, updated_at`
	ea.Deployments = []model.EventApiDeployment{}
	return r.pool.QueryRow(ctx, query,
		ea.Name, ea.Description, ea.Slug, ea.KafkaConnectionID, ea.TopicName,
		ea.RestProduce, ea.RestConsume, ea.SSEEnabled, ea.WebsocketEnabled, ea.WebhookEnabled,
		ea.ContextPath, ea.Plugins, ea.ConsumerGroupPrefix, ea.AutoOffsetReset, ea.SchemaValidation, ea.CreatedBy,
		ea.WebsocketPublish, origins(ea.WebsocketAllowedOrigins),
	).Scan(&ea.ID, &ea.Status, &ea.CreatedAt, &ea.UpdatedAt)
}

// GetByID is the Event API with its deployments; nil when there is none.
func (r *EventApiRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.EventApi, error) {
	ea := &model.EventApi{}
	err := scanEventApi(r.pool.QueryRow(ctx, `SELECT `+eventApiColumns+` FROM event_apis WHERE id = $1`, id), ea)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if ea.Deployments, err = r.ListDeployments(ctx, id); err != nil {
		return nil, err
	}
	ea.MarkOutdated()
	return ea, nil
}

// List is every Event API, the newest first, with its deployments.
func (r *EventApiRepository) List(ctx context.Context) ([]model.EventApi, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+eventApiColumns+` FROM event_apis ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []model.EventApi
	for rows.Next() {
		var ea model.EventApi
		if err := scanEventApi(rows, &ea); err != nil {
			return nil, err
		}
		ea.Deployments = []model.EventApiDeployment{}
		items = append(items, ea)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	deployments, err := r.listDeployments(ctx, `ORDER BY deployed_at DESC`)
	if err != nil {
		return nil, err
	}
	index := make(map[uuid.UUID]int, len(items))
	for i := range items {
		index[items[i].ID] = i
	}
	for _, d := range deployments {
		if i, ok := index[d.EventApiID]; ok {
			items[i].Deployments = append(items[i].Deployments, d)
		}
	}
	for i := range items {
		items[i].MarkOutdated()
	}
	return items, nil
}

// Update saves the Event API's settings. Its slug changes only while it is
// deployed nowhere (ErrEventApiSlugDeployed): the row lock orders the
// check with a deployment's, which holds it too.
func (r *EventApiRepository) Update(ctx context.Context, ea *model.EventApi) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var slug string
	if err := tx.QueryRow(ctx, `SELECT slug FROM event_apis WHERE id = $1 FOR UPDATE`, ea.ID).Scan(&slug); err != nil {
		return err
	}
	if slug != ea.Slug {
		var deployed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM event_api_deployments WHERE event_api_id = $1)`, ea.ID).Scan(&deployed); err != nil {
			return err
		}
		if deployed {
			return ErrEventApiSlugDeployed
		}
	}
	query := `UPDATE event_apis SET name=$1, description=$2, slug=$3, kafka_connection_id=$4, topic_name=$5,
		rest_produce=$6, rest_consume=$7, sse_enabled=$8, websocket_enabled=$9, webhook_enabled=$10,
		context_path=$11, plugins=$12, consumer_group_prefix=$13, auto_offset_reset=$14,
		schema_validation=$15, websocket_publish=$17, websocket_allowed_origins=$18, updated_at=NOW()
		WHERE id=$16
		RETURNING updated_at`
	if err := tx.QueryRow(ctx, query,
		ea.Name, ea.Description, ea.Slug, ea.KafkaConnectionID, ea.TopicName,
		ea.RestProduce, ea.RestConsume, ea.SSEEnabled, ea.WebsocketEnabled, ea.WebhookEnabled,
		ea.ContextPath, ea.Plugins, ea.ConsumerGroupPrefix, ea.AutoOffsetReset, ea.SchemaValidation, ea.ID,
		ea.WebsocketPublish, origins(ea.WebsocketAllowedOrigins),
	).Scan(&ea.UpdatedAt); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// origins stores no list as an empty one: the column is NOT NULL.
func origins(o []string) []string {
	if o == nil {
		return []string{}
	}
	return o
}

// ErrEventApiGone means the row is missing when acquiring its lock.
var ErrEventApiGone = errors.New("the Event API no longer exists")

// DeleteIfUndeployed deletes the Event API when it is deployed nowhere,
// and reports whether it did; ErrEventApiGone when it is already gone.
func (r *EventApiRepository) DeleteIfUndeployed(ctx context.Context, id uuid.UUID) (bool, error) {
	// As for API definitions, wait for a concurrent publication before
	// taking the snapshot used to check for remaining deployments.
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := r.LockForDeployment(ctx, tx, id); err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM event_apis WHERE id = $1
		AND NOT EXISTS (SELECT 1 FROM event_api_deployments WHERE event_api_id = $1)`, id)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// LockForDeployment reads the Event API's slug in tx, a deployment's,
// and holds its row until tx ends. A legacy row can have an empty slug.
func (r *EventApiRepository) LockForDeployment(ctx context.Context, tx pgx.Tx, id uuid.UUID) (string, error) {
	var slug string
	err := tx.QueryRow(ctx, `SELECT slug FROM event_apis WHERE id = $1 FOR UPDATE`, id).Scan(&slug)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrEventApiGone
	}
	return slug, err
}

const eventApiDeploymentColumns = `id, event_api_id, environment_id, route_ids, snapshot,
	deployed_at, deployed_by, promotion_request_id, updated_at`

func scanEventApiDeployment(row pgx.Row) (*model.EventApiDeployment, error) {
	var d model.EventApiDeployment
	err := row.Scan(&d.ID, &d.EventApiID, &d.EnvironmentID, &d.RouteIDs, &d.Snapshot,
		&d.DeployedAt, &d.DeployedBy, &d.PromotionRequestID, &d.UpdatedAt)
	return &d, err
}

func (r *EventApiRepository) listDeployments(ctx context.Context, rest string, args ...any) ([]model.EventApiDeployment, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+eventApiDeploymentColumns+` FROM event_api_deployments `+rest, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []model.EventApiDeployment{}
	for rows.Next() {
		d, err := scanEventApiDeployment(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *d)
	}
	return list, rows.Err()
}

// ListDeployments is the Event API's deployment in each environment it is
// deployed in, the latest first.
func (r *EventApiRepository) ListDeployments(ctx context.Context, id uuid.UUID) ([]model.EventApiDeployment, error) {
	return r.listDeployments(ctx, `WHERE event_api_id = $1 ORDER BY deployed_at DESC`, id)
}

// GetDeployment is the Event API's deployment in env; nil without one.
func (r *EventApiRepository) GetDeployment(ctx context.Context, id, env uuid.UUID) (*model.EventApiDeployment, error) {
	return getEventApiDeployment(ctx, r.pool, id, env)
}

// GetDeploymentTx is GetDeployment in tx.
func (r *EventApiRepository) GetDeploymentTx(ctx context.Context, tx pgx.Tx, id, env uuid.UUID) (*model.EventApiDeployment, error) {
	return getEventApiDeployment(ctx, tx, id, env)
}

func getEventApiDeployment(ctx context.Context, q rowQuerier, id, env uuid.UUID) (*model.EventApiDeployment, error) {
	d, err := scanEventApiDeployment(q.QueryRow(ctx, `SELECT `+eventApiDeploymentColumns+`
		FROM event_api_deployments WHERE event_api_id = $1 AND environment_id = $2`, id, env))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return d, err
}

// UpsertDeployment records, in tx, the Event API's deployment in env: its
// routes and the snapshot they were built from. It is of no promotion.
func (r *EventApiRepository) UpsertDeployment(ctx context.Context, tx pgx.Tx, id, env uuid.UUID, routeIDs []string, snapshot json.RawMessage, by *uuid.UUID) (*model.EventApiDeployment, error) {
	if routeIDs == nil {
		routeIDs = []string{}
	}
	routes, err := json.Marshal(routeIDs)
	if err != nil {
		return nil, err
	}
	return scanEventApiDeployment(tx.QueryRow(ctx, `INSERT INTO event_api_deployments
		(event_api_id, environment_id, route_ids, snapshot, deployed_by)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (event_api_id, environment_id) DO UPDATE SET
			route_ids = EXCLUDED.route_ids, snapshot = EXCLUDED.snapshot,
			deployed_at = NOW(), deployed_by = EXCLUDED.deployed_by,
			promotion_request_id = NULL, updated_at = NOW()
		RETURNING `+eventApiDeploymentColumns, id, env, routes, snapshot, by))
}

// DeleteDeployment removes, in tx, the Event API's deployment in env.
func (r *EventApiRepository) DeleteDeployment(ctx context.Context, tx pgx.Tx, id, env uuid.UUID) error {
	_, err := tx.Exec(ctx, `DELETE FROM event_api_deployments WHERE event_api_id = $1 AND environment_id = $2`, id, env)
	return err
}

// SetDeploymentPromotion records, in tx, that the Event API's deployment
// in env is of promotion (nil: of none).
func (r *EventApiRepository) SetDeploymentPromotion(ctx context.Context, tx pgx.Tx, id, env uuid.UUID, promotion *uuid.UUID) error {
	tag, err := tx.Exec(ctx, `UPDATE event_api_deployments SET promotion_request_id = $3
		WHERE event_api_id = $1 AND environment_id = $2`, id, env, promotion)
	if err != nil {
		return fmt.Errorf("recording the deployment's promotion: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("recording the deployment's promotion: no deployment")
	}
	return nil
}

// NamesUsingConnection are the names of the Event APIs on the connection.
func (r *EventApiRepository) NamesUsingConnection(ctx context.Context, conn uuid.UUID) ([]string, error) {
	rows, err := r.pool.Query(ctx, `SELECT name FROM event_apis WHERE kafka_connection_id = $1 ORDER BY name`, conn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	return names, rows.Err()
}

// ConnectionType is the kind of a connection, kafka or nats; "" when there
// is no such connection.
func (r *EventApiRepository) ConnectionType(ctx context.Context, id uuid.UUID) (string, error) {
	var kind string
	err := r.pool.QueryRow(ctx, `SELECT COALESCE(connection_type, 'kafka') FROM kafka_connections WHERE id = $1`, id).Scan(&kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return kind, err
}
