-- API tokens: automation (Terraform, an operator, an MCP server) calls the
-- admin API on behalf of an account, its owner: a person, or a service
-- account (below). A token's permissions are checked against its owner's
-- role on each request, so disabling the owner or narrowing the role takes
-- effect at once.
--
-- Only the SHA-256 of the token is kept; prefix is its first characters,
-- to tell tokens apart. A revoked token stays, for the audit log.
CREATE TABLE IF NOT EXISTS api_tokens (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name         VARCHAR(100) NOT NULL,
    description  TEXT NOT NULL DEFAULT '',
    owner_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_by   UUID REFERENCES users(id) ON DELETE SET NULL,
    token_hash   CHAR(64) NOT NULL UNIQUE,
    prefix       VARCHAR(16) NOT NULL,
    permissions  JSONB NOT NULL,
    expires_at   TIMESTAMPTZ NOT NULL,
    last_used_at TIMESTAMPTZ,
    last_used_ip TEXT NOT NULL DEFAULT '',
    revoked_at   TIMESTAMPTZ,
    revoked_by   UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_api_tokens_owner_id ON api_tokens(owner_id);

-- The token an audited action came with, if any, as it was named then. A
-- writer that does not know the columns (a binary from before this
-- migration) leaves them empty.
ALTER TABLE audit_logs
    ADD COLUMN IF NOT EXISTS api_token_id UUID,
    ADD COLUMN IF NOT EXISTS api_token_name TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_audit_logs_api_token_id ON audit_logs(api_token_id)
    WHERE api_token_id IS NOT NULL;

-- Service accounts: an automation's identity, which no person owns. It is
-- an account of kind service: a role, no password, email, second factor,
-- session or single sign-on; it acts only with its tokens (owner_id), and
-- outlives the person who created it (created_by). A person is a person
-- however the account was made, with or without a password.
--
-- The kind is fixed at creation, and so is a service account's name. A
-- service account is suspended (is_active) and back, or retired for good
-- (retired_at): inactive, its name kept, its history kept.
ALTER TABLE users
    ADD COLUMN IF NOT EXISTS kind VARCHAR(16) NOT NULL DEFAULT 'person',
    ADD COLUMN IF NOT EXISTS description TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS retired_at TIMESTAMPTZ;

ALTER TABLE users
    ADD CONSTRAINT users_kind_valid CHECK (kind IN ('person', 'service')),
    ADD CONSTRAINT users_service_without_credentials CHECK (kind = 'person' OR
        (password_hash IS NULL AND email IS NULL AND totp_secret = '' AND NOT totp_enabled)),
    ADD CONSTRAINT users_retired_service CHECK (retired_at IS NULL OR (kind = 'service' AND NOT is_active));

CREATE OR REPLACE FUNCTION users_guard_service_accounts() RETURNS trigger AS $$
BEGIN
    IF NEW.kind IS DISTINCT FROM OLD.kind THEN
        RAISE EXCEPTION 'the kind of an account is fixed' USING ERRCODE = 'check_violation';
    END IF;
    IF OLD.kind = 'service' AND NEW.username IS DISTINCT FROM OLD.username THEN
        RAISE EXCEPTION 'the name of a service account is fixed' USING ERRCODE = 'check_violation';
    END IF;
    IF OLD.retired_at IS NOT NULL AND (NEW.retired_at IS DISTINCT FROM OLD.retired_at OR NEW.is_active) THEN
        RAISE EXCEPTION 'a retired service account is retired for good' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER users_guard_service_accounts BEFORE UPDATE ON users
    FOR EACH ROW EXECUTE FUNCTION users_guard_service_accounts();

-- A session (refresh token) or a single sign-on identity is a person's.
CREATE OR REPLACE FUNCTION refuse_service_account_sign_in() RETURNS trigger AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM users WHERE id = NEW.user_id AND kind = 'service') THEN
        RAISE EXCEPTION 'a service account does not sign in' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER refresh_tokens_people_only BEFORE INSERT OR UPDATE OF user_id ON refresh_tokens
    FOR EACH ROW EXECUTE FUNCTION refuse_service_account_sign_in();
CREATE TRIGGER user_oauth_links_people_only BEFORE INSERT OR UPDATE OF user_id ON user_oauth_links
    FOR EACH ROW EXECUTE FUNCTION refuse_service_account_sign_in();

-- Who acted, for each audit entry: a person, or a service account. Entries
-- written before, or by a binary that does not know the column, are a
-- person's.
ALTER TABLE audit_logs
    ADD COLUMN IF NOT EXISTS actor_kind VARCHAR(16) NOT NULL DEFAULT 'person',
    ADD CONSTRAINT audit_logs_actor_kind_valid CHECK (actor_kind IN ('person', 'service'));
