// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"fmt"
)

// clickhouseDDL contains the DDL statements to create ClickHouse tables.
var clickhouseDDL = []string{
	// Request traces
	`CREATE TABLE IF NOT EXISTS request_traces (
		id              UInt64,
		trace_id        String,
		root_span_id    String,
		service_name    LowCardinality(String),
		route_id        LowCardinality(String),
		route_name      LowCardinality(String),
		method          LowCardinality(String),
		uri             String,
		status_code     UInt16,
		duration_ns     Int64,
		spans           String,
		attributes      String,
		created_at      DateTime64(3, 'UTC')
	) ENGINE = MergeTree()
	PARTITION BY toYYYYMM(created_at)
	ORDER BY (created_at, trace_id)
	TTL toDateTime(created_at) + INTERVAL 30 DAY
	SETTINGS index_granularity = 8192`,

	// Bloom filter indexes for fast lookups
	`ALTER TABLE request_traces ADD INDEX IF NOT EXISTS idx_trace_id trace_id TYPE bloom_filter(0.01) GRANULARITY 4`,
	`ALTER TABLE request_traces ADD INDEX IF NOT EXISTS idx_route_id route_id TYPE bloom_filter(0.01) GRANULARITY 4`,

	// Per-minute metrics
	`CREATE TABLE IF NOT EXISTS metrics_1m (
		ts                DateTime('UTC'),
		route_id          LowCardinality(String),
		route_name        LowCardinality(String),
		consumer_name     LowCardinality(String),
		requests_total    UInt32,
		status_2xx        UInt32,
		status_3xx        UInt32,
		status_4xx        UInt32,
		status_5xx        UInt32,
		latency_sum       Float64,
		latency_count     UInt32,
		latency_p50       Float64,
		latency_p95       Float64,
		latency_p99       Float64,
		bandwidth_ingress UInt64,
		bandwidth_egress  UInt64,
		environment_id    UUID
	) ENGINE = SummingMergeTree((requests_total, status_2xx, status_3xx, status_4xx, status_5xx,
		latency_sum, latency_count, bandwidth_ingress, bandwidth_egress))
	PARTITION BY toYYYYMM(ts)
	ORDER BY (ts, route_id, consumer_name, environment_id)
	TTL ts + INTERVAL 7 DAY
	SETTINGS index_granularity = 8192`,

	// Hourly metrics
	`CREATE TABLE IF NOT EXISTS metrics_1h (
		ts                DateTime('UTC'),
		route_id          LowCardinality(String),
		route_name        LowCardinality(String),
		consumer_name     LowCardinality(String),
		requests_total    UInt32,
		status_2xx        UInt32,
		status_3xx        UInt32,
		status_4xx        UInt32,
		status_5xx        UInt32,
		latency_sum       Float64,
		latency_count     UInt32,
		latency_p50       Float64,
		latency_p95       Float64,
		latency_p99       Float64,
		bandwidth_ingress UInt64,
		bandwidth_egress  UInt64,
		environment_id    UUID
	) ENGINE = SummingMergeTree((requests_total, status_2xx, status_3xx, status_4xx, status_5xx,
		latency_sum, latency_count, bandwidth_ingress, bandwidth_egress))
	PARTITION BY toYYYYMM(ts)
	ORDER BY (ts, route_id, consumer_name, environment_id)
	TTL ts + INTERVAL 90 DAY
	SETTINGS index_granularity = 8192`,

	// Daily metrics
	`CREATE TABLE IF NOT EXISTS metrics_1d (
		ts                DateTime('UTC'),
		route_id          LowCardinality(String),
		route_name        LowCardinality(String),
		consumer_name     LowCardinality(String),
		requests_total    UInt32,
		status_2xx        UInt32,
		status_3xx        UInt32,
		status_4xx        UInt32,
		status_5xx        UInt32,
		latency_sum       Float64,
		latency_count     UInt32,
		latency_p50       Float64,
		latency_p95       Float64,
		latency_p99       Float64,
		bandwidth_ingress UInt64,
		bandwidth_egress  UInt64,
		environment_id    UUID
	) ENGINE = SummingMergeTree((requests_total, status_2xx, status_3xx, status_4xx, status_5xx,
		latency_sum, latency_count, bandwidth_ingress, bandwidth_egress))
	PARTITION BY toYYYYMM(ts)
	ORDER BY (ts, route_id, consumer_name, environment_id)
	SETTINGS index_granularity = 8192`,
}

// EnsureClickHouseSchema runs DDL to create required tables.
func EnsureClickHouseSchema(ctx context.Context, conn ClickHouseConn) error {
	for _, ddl := range clickhouseDDL {
		if err := conn.Exec(ctx, ddl); err != nil {
			return fmt.Errorf("exec ddl: %w", err)
		}
	}
	return addMetricsEnvironment(ctx, conn)
}

// addMetricsEnvironment gives the metrics tables made before metrics had
// an environment their environment_id, in the summing key: rows of two
// environments with the same route and consumer stay apart. ClickHouse
// extends a sorting key only with a column the same ALTER adds, so it
// runs only where the column is missing. Earlier rows get the nil UUID
// (no environment).
func addMetricsEnvironment(ctx context.Context, conn ClickHouseConn) error {
	for _, table := range []string{"metrics_1m", "metrics_1h", "metrics_1d"} {
		var n uint64
		if err := conn.QueryRow(ctx, `SELECT count() FROM system.columns
			WHERE database = currentDatabase() AND table = ? AND name = 'environment_id'`, table).Scan(&n); err != nil {
			return fmt.Errorf("columns of %s: %w", table, err)
		}
		if n > 0 {
			continue
		}
		if err := conn.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN environment_id UUID,
			MODIFY ORDER BY (ts, route_id, consumer_name, environment_id)`, table)); err != nil {
			return fmt.Errorf("environment of %s: %w", table, err)
		}
	}
	return nil
}
