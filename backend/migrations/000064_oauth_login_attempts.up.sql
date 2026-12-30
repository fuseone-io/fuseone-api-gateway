-- An OAuth sign-in this server started. The callback completes it once: the
-- row is deleted when it is used, whatever the outcome. Only hashes of the
-- state and of the browser binding are kept. The PKCE verifier is kept as is
-- until the code exchange, at most until expires_at.
CREATE TABLE oauth_login_attempts (
    state_hash    TEXT PRIMARY KEY,
    binding_hash  TEXT NOT NULL,
    provider      VARCHAR(50) NOT NULL,
    redirect_uri  TEXT NOT NULL,
    code_verifier TEXT NOT NULL,
    expires_at    TIMESTAMPTZ NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_oauth_login_attempts_expires_at ON oauth_login_attempts (expires_at);
