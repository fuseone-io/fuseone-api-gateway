-- Every Event Gateway replica writes its own row per minute and Event API
-- (instance: the pod's name), and the console adds them up. The latency is
-- kept as the total of the minute's produce requests, so the average holds
-- across replicas. Rows written before the upgrade keep instance ''.
ALTER TABLE event_gateway_metrics
    ADD COLUMN instance TEXT NOT NULL DEFAULT '',
    ADD COLUMN produce_latency_us BIGINT NOT NULL DEFAULT 0;

UPDATE event_gateway_metrics
SET produce_latency_us = round(produce_latency_avg * 1000 * produce_total)::bigint
WHERE produce_total > 0;

ALTER TABLE event_gateway_metrics
    DROP COLUMN produce_latency_avg,
    DROP CONSTRAINT event_gateway_metrics_ts_event_api_id_key,
    ADD CONSTRAINT event_gateway_metrics_ts_event_api_id_instance_key UNIQUE (ts, event_api_id, instance);

-- The console reads one Event API over a time range.
DROP INDEX IF EXISTS idx_eg_metrics_api;
CREATE INDEX idx_eg_metrics_api_ts ON event_gateway_metrics (event_api_id, ts);
