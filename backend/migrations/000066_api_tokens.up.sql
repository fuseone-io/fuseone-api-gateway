-- API tokens: automation (Terraform, an operator, an MCP server) calls the
-- admin API on behalf of a user, its owner. A service account is a user
-- without a password that owns tokens. A token's permissions are checked
-- against its owner's role on each request, so disabling the owner or
-- narrowing the role takes effect at once.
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
