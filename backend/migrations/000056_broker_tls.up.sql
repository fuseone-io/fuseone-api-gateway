-- TLS for broker connections (Kafka SSL / SASL_SSL, NATS): a CA bundle to
-- verify the servers instead of the system's roots, and a client
-- certificate for mutual TLS, in PEM. The API never returns the key.
ALTER TABLE kafka_connections
    ADD COLUMN IF NOT EXISTS tls_ca_cert     TEXT,
    ADD COLUMN IF NOT EXISTS tls_client_cert TEXT,
    ADD COLUMN IF NOT EXISTS tls_client_key  TEXT;

-- The clients used SASL when a connection had a mechanism, a username and
-- a password, whatever its protocol, and never TLS. Now each protocol does
-- what it says: connections that used SASL under PLAINTEXT or SSL get the
-- protocol that names it, and SASL settings the clients did not use are
-- cleared, as the API does on save. The protocol is first written as the
-- API now takes it.
UPDATE kafka_connections
   SET security_protocol = upper(btrim(security_protocol)),
       updated_at = NOW()
 WHERE security_protocol <> upper(btrim(security_protocol))
   AND upper(btrim(security_protocol)) IN ('PLAINTEXT', 'SSL', 'SASL_PLAINTEXT', 'SASL_SSL');

UPDATE kafka_connections
   SET security_protocol = CASE security_protocol
                               WHEN 'PLAINTEXT' THEN 'SASL_PLAINTEXT'
                               WHEN 'SSL' THEN 'SASL_SSL'
                           END,
       updated_at = NOW()
 WHERE COALESCE(connection_type, 'kafka') = 'kafka'
   AND security_protocol IN ('PLAINTEXT', 'SSL')
   AND btrim(COALESCE(sasl_mechanism, '')) <> ''
   AND COALESCE(sasl_username, '') <> ''
   AND COALESCE(sasl_password, '') <> '';

UPDATE kafka_connections
   SET sasl_mechanism = NULL,
       sasl_username = NULL,
       sasl_password = NULL,
       updated_at = NOW()
 WHERE COALESCE(connection_type, 'kafka') = 'kafka'
   AND security_protocol IN ('PLAINTEXT', 'SSL')
   AND (sasl_mechanism IS NOT NULL OR sasl_username IS NOT NULL OR sasl_password IS NOT NULL);
