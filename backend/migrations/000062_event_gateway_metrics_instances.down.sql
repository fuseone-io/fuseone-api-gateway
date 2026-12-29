-- One row per minute and Event API again: the replicas' rows are added up,
-- the gauges too, and the latency becomes the minute's average.
DROP INDEX IF EXISTS idx_eg_metrics_api_ts;
CREATE INDEX idx_eg_metrics_api ON event_gateway_metrics (event_api_id);

ALTER TABLE event_gateway_metrics
    DROP CONSTRAINT event_gateway_metrics_ts_event_api_id_instance_key;

WITH replicas AS (
    DELETE FROM event_gateway_metrics RETURNING *
)
INSERT INTO event_gateway_metrics (
    ts, event_api_id, instance,
    produce_total, produce_errors, produce_latency_us,
    consume_total, consume_messages,
    sse_connections, sse_messages,
    ws_connections, ws_messages_in, ws_messages_out,
    webhook_total, webhook_success, webhook_failed)
SELECT ts, event_api_id, '',
    sum(produce_total), sum(produce_errors), sum(produce_latency_us),
    sum(consume_total), sum(consume_messages),
    sum(sse_connections), sum(sse_messages),
    sum(ws_connections), sum(ws_messages_in), sum(ws_messages_out),
    sum(webhook_total), sum(webhook_success), sum(webhook_failed)
FROM replicas
GROUP BY ts, event_api_id;

ALTER TABLE event_gateway_metrics
    ADD COLUMN produce_latency_avg DOUBLE PRECISION NOT NULL DEFAULT 0;

UPDATE event_gateway_metrics
SET produce_latency_avg = produce_latency_us::double precision / 1000 / produce_total
WHERE produce_total > 0;

ALTER TABLE event_gateway_metrics
    DROP COLUMN instance,
    DROP COLUMN produce_latency_us,
    ADD CONSTRAINT event_gateway_metrics_ts_event_api_id_key UNIQUE (ts, event_api_id);
