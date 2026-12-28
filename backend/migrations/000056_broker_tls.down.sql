-- Back up the database before reverting. Dropping these columns removes
-- all saved TLS material. Reapplying the up migration cannot recover it.
-- The normalized protocols and SASL data changes remain in place.
ALTER TABLE kafka_connections
    DROP COLUMN IF EXISTS tls_client_key,
    DROP COLUMN IF EXISTS tls_client_cert,
    DROP COLUMN IF EXISTS tls_ca_cert;
