-- Rows of different environments with the same key are summed back into
-- one before the old keys return.
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['metrics_1m', 'metrics_1h', 'metrics_1d']
    LOOP
        EXECUTE format('ALTER TABLE %I DROP CONSTRAINT %I', t, t || '_env_key');
        EXECUTE format($q$
            WITH keep AS (
                SELECT min(id) AS id, ts, route_id, consumer_name,
                       sum(requests_total) r, sum(status_2xx) s2, sum(status_3xx) s3,
                       sum(status_4xx) s4, sum(status_5xx) s5, sum(latency_sum) ls,
                       sum(latency_count) lc, sum(bandwidth_ingress) bi, sum(bandwidth_egress) be
                FROM %1$I GROUP BY ts, route_id, consumer_name HAVING count(*) > 1),
            gone AS (
                DELETE FROM %1$I m USING keep k
                WHERE m.ts = k.ts AND m.route_id = k.route_id
                  AND m.consumer_name = k.consumer_name AND m.id <> k.id)
            UPDATE %1$I m SET requests_total = k.r, status_2xx = k.s2, status_3xx = k.s3,
                status_4xx = k.s4, status_5xx = k.s5, latency_sum = k.ls, latency_count = k.lc,
                bandwidth_ingress = k.bi, bandwidth_egress = k.be
            FROM keep k WHERE m.id = k.id$q$, t);
        EXECUTE format('ALTER TABLE %I DROP COLUMN environment_id', t);
        EXECUTE format('ALTER TABLE %I ADD CONSTRAINT %I UNIQUE (ts, route_id, consumer_name)',
                       t, t || '_ts_route_consumer_key');
    END LOOP;
    FOREACH t IN ARRAY ARRAY['ai_token_metrics_1m', 'ai_token_metrics_1h', 'ai_token_metrics_1d']
    LOOP
        EXECUTE format('ALTER TABLE %I DROP CONSTRAINT %I', t, t || '_env_key');
        EXECUTE format($q$
            WITH keep AS (
                SELECT min(id) AS id, ts, route_id, consumer_name, provider, model,
                       sum(requests) r, sum(prompt_tokens) p, sum(completion_tokens) c,
                       sum(total_tokens) tt, sum(estimated_cost_usd) cost
                FROM %1$I GROUP BY ts, route_id, consumer_name, provider, model HAVING count(*) > 1),
            gone AS (
                DELETE FROM %1$I m USING keep k
                WHERE m.ts = k.ts AND m.route_id = k.route_id AND m.consumer_name = k.consumer_name
                  AND m.provider = k.provider AND m.model = k.model AND m.id <> k.id)
            UPDATE %1$I m SET requests = k.r, prompt_tokens = k.p, completion_tokens = k.c,
                total_tokens = k.tt, estimated_cost_usd = k.cost
            FROM keep k WHERE m.id = k.id$q$, t);
        EXECUTE format('ALTER TABLE %I DROP COLUMN environment_id', t);
        EXECUTE format('ALTER TABLE %I ADD UNIQUE (ts, route_id, consumer_name, provider, model)', t);
    END LOOP;
END
$$;
