-- How the Event Gateway sets up the JetStream streams it creates for a
-- connection: {"retention", "storage", "replicas", "max_age_seconds"}.
-- NULL keeps the defaults. Existing streams are used as they are.
ALTER TABLE kafka_connections ADD COLUMN nats_stream JSONB;
