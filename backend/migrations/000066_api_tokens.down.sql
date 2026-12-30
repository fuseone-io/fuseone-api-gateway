DROP INDEX IF EXISTS idx_audit_logs_api_token_id;
ALTER TABLE audit_logs
    DROP COLUMN IF EXISTS api_token_name,
    DROP COLUMN IF EXISTS api_token_id;
DROP TABLE IF EXISTS api_tokens;
