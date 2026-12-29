// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

type EGMetricsHandler struct {
	pool   *pgxpool.Pool
	logger *zap.Logger
}

func NewEGMetricsHandler(pool *pgxpool.Pool, logger *zap.Logger) *EGMetricsHandler {
	return &EGMetricsHandler{pool: pool, logger: logger}
}

// TimeSeries godoc
// GET /api/kafka/event-apis/:id/metrics?range=1h|6h|24h|7d
type egMetricsRow struct {
	Ts              time.Time `json:"ts"`
	ProduceTotal    int64     `json:"produce_total"`
	ProduceErrors   int64     `json:"produce_errors"`
	ProduceLatency  float64   `json:"produce_latency_avg"`
	ConsumeTotal    int64     `json:"consume_total"`
	ConsumeMessages int64     `json:"consume_messages"`
	SSEConnections  int64     `json:"sse_connections"`
	SSEMessages     int64     `json:"sse_messages"`
	WSConnections   int64     `json:"ws_connections"`
	WSMessagesIn    int64     `json:"ws_messages_in"`
	WSMessagesOut   int64     `json:"ws_messages_out"`
	WebhookTotal    int64     `json:"webhook_total"`
	WebhookSuccess  int64     `json:"webhook_success"`
	WebhookFailed   int64     `json:"webhook_failed"`
}

type egMetricsSummary struct {
	ProduceTotal    int64   `json:"produce_total"`
	ProduceErrors   int64   `json:"produce_errors"`
	ProduceLatency  float64 `json:"produce_latency_avg"`
	ConsumeTotal    int64   `json:"consume_total"`
	ConsumeMessages int64   `json:"consume_messages"`
	SSEConnections  int64   `json:"sse_connections"`
	SSEMessages     int64   `json:"sse_messages"`
	WSConnections   int64   `json:"ws_connections"`
	WSMessagesIn    int64   `json:"ws_messages_in"`
	WSMessagesOut   int64   `json:"ws_messages_out"`
	WebhookTotal    int64   `json:"webhook_total"`
	WebhookSuccess  int64   `json:"webhook_success"`
	WebhookFailed   int64   `json:"webhook_failed"`
}

var egValidRanges = map[string]string{
	"1h":  "1 hour",
	"6h":  "6 hours",
	"24h": "24 hours",
	"7d":  "7 days",
	"30d": "30 days",
}

// egMetricsArgs reads the Event API and the range of a metrics request.
func egMetricsArgs(c *gin.Context) (id uuid.UUID, interval string, ok bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid event API ID"}})
		return uuid.Nil, "", false
	}
	interval, ok = egValidRanges[c.DefaultQuery("range", "24h")]
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid range"}})
		return uuid.Nil, "", false
	}
	return id, interval, true
}

// egMinutes adds up, per minute, the rows every Event Gateway replica
// wrote: the counters, and the sessions open in all of them. The latency
// is the minute's average over every replica's requests.
const egMinutes = `
	SELECT ts,
		sum(produce_total)::bigint AS produce_total,
		sum(produce_errors)::bigint AS produce_errors,
		sum(produce_latency_us)::bigint AS produce_latency_us,
		sum(consume_total)::bigint AS consume_total,
		sum(consume_messages)::bigint AS consume_messages,
		sum(sse_connections)::bigint AS sse_connections,
		sum(sse_messages)::bigint AS sse_messages,
		sum(ws_connections)::bigint AS ws_connections,
		sum(ws_messages_in)::bigint AS ws_messages_in,
		sum(ws_messages_out)::bigint AS ws_messages_out,
		sum(webhook_total)::bigint AS webhook_total,
		sum(webhook_success)::bigint AS webhook_success,
		sum(webhook_failed)::bigint AS webhook_failed
	FROM event_gateway_metrics
	WHERE event_api_id = $1 AND ts >= NOW() - $2::interval
	GROUP BY ts`

// egLatencyMs is the average produce latency, in milliseconds, of a
// total in microseconds over a request count.
const egLatencyMs = `COALESCE(%s::double precision / NULLIF(%s, 0) / 1000, 0)`

func (h *EGMetricsHandler) TimeSeries(c *gin.Context) {
	id, interval, ok := egMetricsArgs(c)
	if !ok {
		return
	}

	rows, err := h.pool.Query(c.Request.Context(), `
		SELECT ts, produce_total, produce_errors, `+fmt.Sprintf(egLatencyMs, "produce_latency_us", "produce_total")+`,
			consume_total, consume_messages,
			sse_connections, sse_messages,
			ws_connections, ws_messages_in, ws_messages_out,
			webhook_total, webhook_success, webhook_failed
		FROM (`+egMinutes+`) m
		ORDER BY ts ASC
	`, id, interval)
	if err != nil {
		h.logger.Error("query eg metrics timeseries", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "query failed"}})
		return
	}
	defer rows.Close()

	result := []egMetricsRow{}
	for rows.Next() {
		var r egMetricsRow
		if err := rows.Scan(
			&r.Ts, &r.ProduceTotal, &r.ProduceErrors, &r.ProduceLatency,
			&r.ConsumeTotal, &r.ConsumeMessages,
			&r.SSEConnections, &r.SSEMessages,
			&r.WSConnections, &r.WSMessagesIn, &r.WSMessagesOut,
			&r.WebhookTotal, &r.WebhookSuccess, &r.WebhookFailed,
		); err != nil {
			h.logger.Error("scan eg metrics row", zap.Error(err))
			c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "query failed"}})
			return
		}
		result = append(result, r)
	}
	if err := rows.Err(); err != nil {
		h.logger.Error("read eg metrics timeseries", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "query failed"}})
		return
	}

	c.JSON(http.StatusOK, gin.H{"data": result})
}

// Summary adds up the range. The sessions are the most open in one minute.
func (h *EGMetricsHandler) Summary(c *gin.Context) {
	id, interval, ok := egMetricsArgs(c)
	if !ok {
		return
	}

	var s egMetricsSummary
	err := h.pool.QueryRow(c.Request.Context(), `
		SELECT
			COALESCE(sum(produce_total), 0)::bigint,
			COALESCE(sum(produce_errors), 0)::bigint,
			`+fmt.Sprintf(egLatencyMs, "sum(produce_latency_us)", "sum(produce_total)")+`,
			COALESCE(sum(consume_total), 0)::bigint,
			COALESCE(sum(consume_messages), 0)::bigint,
			COALESCE(max(sse_connections), 0)::bigint,
			COALESCE(sum(sse_messages), 0)::bigint,
			COALESCE(max(ws_connections), 0)::bigint,
			COALESCE(sum(ws_messages_in), 0)::bigint,
			COALESCE(sum(ws_messages_out), 0)::bigint,
			COALESCE(sum(webhook_total), 0)::bigint,
			COALESCE(sum(webhook_success), 0)::bigint,
			COALESCE(sum(webhook_failed), 0)::bigint
		FROM (`+egMinutes+`) m
	`, id, interval).Scan(
		&s.ProduceTotal, &s.ProduceErrors, &s.ProduceLatency,
		&s.ConsumeTotal, &s.ConsumeMessages,
		&s.SSEConnections, &s.SSEMessages,
		&s.WSConnections, &s.WSMessagesIn, &s.WSMessagesOut,
		&s.WebhookTotal, &s.WebhookSuccess, &s.WebhookFailed,
	)
	if err != nil {
		h.logger.Error("query eg metrics summary", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "query failed"}})
		return
	}

	c.JSON(http.StatusOK, gin.H{"data": s})
}
