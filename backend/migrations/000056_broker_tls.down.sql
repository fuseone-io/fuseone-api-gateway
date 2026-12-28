-- The protocol and SASL fixes of the up migration stay: earlier releases
-- ignored the protocol for SASL and never used the cleared settings.
ALTER TABLE kafka_connections
    DROP COLUMN IF EXISTS tls_client_key,
    DROP COLUMN IF EXISTS tls_client_cert,
    DROP COLUMN IF EXISTS tls_ca_cert;
