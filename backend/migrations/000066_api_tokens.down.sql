-- The way back would make service accounts people, or lose who acted: it
-- is refused while any exists, retired ones included.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM users WHERE kind = 'service') THEN
        RAISE EXCEPTION 'service accounts exist: 000066 cannot be undone without losing them';
    END IF;
END;
$$;

ALTER TABLE audit_logs
    DROP CONSTRAINT IF EXISTS audit_logs_actor_kind_valid,
    DROP COLUMN IF EXISTS actor_kind;
DROP TRIGGER IF EXISTS user_oauth_links_people_only ON user_oauth_links;
DROP TRIGGER IF EXISTS refresh_tokens_people_only ON refresh_tokens;
DROP FUNCTION IF EXISTS refuse_service_account_sign_in();
DROP TRIGGER IF EXISTS users_guard_service_accounts ON users;
DROP FUNCTION IF EXISTS users_guard_service_accounts();
ALTER TABLE users
    DROP CONSTRAINT IF EXISTS users_retired_service,
    DROP CONSTRAINT IF EXISTS users_service_without_credentials,
    DROP CONSTRAINT IF EXISTS users_kind_valid,
    DROP COLUMN IF EXISTS retired_at,
    DROP COLUMN IF EXISTS created_by,
    DROP COLUMN IF EXISTS description,
    DROP COLUMN IF EXISTS kind;

DROP INDEX IF EXISTS idx_audit_logs_api_token_id;
ALTER TABLE audit_logs
    DROP COLUMN IF EXISTS api_token_name,
    DROP COLUMN IF EXISTS api_token_id;
DROP TABLE IF EXISTS api_tokens;
