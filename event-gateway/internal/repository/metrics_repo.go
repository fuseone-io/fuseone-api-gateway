// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fuseone/event-gateway/internal/metrics"
)

// MetricsRepository writes the console's per-minute samples
// (event_gateway_metrics): a row per Event API, minute and replica.
type MetricsRepository struct {
	pool *pgxpool.Pool
}

func NewMetricsRepository(pool *pgxpool.Pool) *MetricsRepository {
	return &MetricsRepository{pool: pool}
}

// WriteSamples writes a replica's minute in one statement. A row already
// there (a restart under the same instance name) adds the counters and
// takes the new gauges. Event APIs deleted meanwhile are skipped.
func (r *MetricsRepository) WriteSamples(ctx context.Context, ts time.Time, instance string, samples []metrics.Sample) error {
	n := len(samples)
	ids := make([]uuid.UUID, n)
	cols := make([][]int64, 13)
	for i := range cols {
		cols[i] = make([]int64, n)
	}
	for i, s := range samples {
		ids[i] = s.EventApiID
		for j, v := range []int64{
			s.ProduceTotal, s.ProduceErrors, s.ProduceLatencyUs,
			s.ConsumeTotal, s.ConsumeMessages,
			s.SSEConnections, s.SSEMessages,
			s.WSConnections, s.WSMessagesIn, s.WSMessagesOut,
			s.WebhookTotal, s.WebhookSuccess, s.WebhookFailed,
		} {
			cols[j][i] = v
		}
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO event_gateway_metrics (
			ts, instance, event_api_id,
			produce_total, produce_errors, produce_latency_us,
			consume_total, consume_messages,
			sse_connections, sse_messages,
			ws_connections, ws_messages_in, ws_messages_out,
			webhook_total, webhook_success, webhook_failed)
		SELECT $1, $2, s.id,
			s.produce_total, s.produce_errors, s.produce_latency_us,
			s.consume_total, s.consume_messages,
			s.sse_connections, s.sse_messages,
			s.ws_connections, s.ws_messages_in, s.ws_messages_out,
			s.webhook_total, s.webhook_success, s.webhook_failed
		FROM unnest($3::uuid[],
			$4::bigint[], $5::bigint[], $6::bigint[],
			$7::bigint[], $8::bigint[],
			$9::bigint[], $10::bigint[],
			$11::bigint[], $12::bigint[], $13::bigint[],
			$14::bigint[], $15::bigint[], $16::bigint[]) AS s(id,
			produce_total, produce_errors, produce_latency_us,
			consume_total, consume_messages,
			sse_connections, sse_messages,
			ws_connections, ws_messages_in, ws_messages_out,
			webhook_total, webhook_success, webhook_failed)
		JOIN event_apis e ON e.id = s.id
		ON CONFLICT (ts, event_api_id, instance) DO UPDATE SET
			produce_total = event_gateway_metrics.produce_total + EXCLUDED.produce_total,
			produce_errors = event_gateway_metrics.produce_errors + EXCLUDED.produce_errors,
			produce_latency_us = event_gateway_metrics.produce_latency_us + EXCLUDED.produce_latency_us,
			consume_total = event_gateway_metrics.consume_total + EXCLUDED.consume_total,
			consume_messages = event_gateway_metrics.consume_messages + EXCLUDED.consume_messages,
			sse_connections = EXCLUDED.sse_connections,
			sse_messages = event_gateway_metrics.sse_messages + EXCLUDED.sse_messages,
			ws_connections = EXCLUDED.ws_connections,
			ws_messages_in = event_gateway_metrics.ws_messages_in + EXCLUDED.ws_messages_in,
			ws_messages_out = event_gateway_metrics.ws_messages_out + EXCLUDED.ws_messages_out,
			webhook_total = event_gateway_metrics.webhook_total + EXCLUDED.webhook_total,
			webhook_success = event_gateway_metrics.webhook_success + EXCLUDED.webhook_success,
			webhook_failed = event_gateway_metrics.webhook_failed + EXCLUDED.webhook_failed`,
		ts, instance, ids,
		cols[0], cols[1], cols[2], cols[3], cols[4], cols[5], cols[6],
		cols[7], cols[8], cols[9], cols[10], cols[11], cols[12])
	return err
}

// PurgeSamples deletes up to limit samples older than before.
func (r *MetricsRepository) PurgeSamples(ctx context.Context, before time.Time, limit int) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM event_gateway_metrics WHERE ctid = ANY(ARRAY(
			SELECT ctid FROM event_gateway_metrics WHERE ts < $1 LIMIT $2))`, before, limit)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
