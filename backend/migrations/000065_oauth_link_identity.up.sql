-- An OAuth link names the provider configuration and the identity source
-- whose subject it trusts. Links made before this migration name neither,
-- and no longer sign anyone in until they are reviewed and completed.
ALTER TABLE user_oauth_links
    ADD COLUMN provider_id     UUID REFERENCES oauth_providers(id) ON DELETE CASCADE,
    ADD COLUMN identity_source TEXT;

DROP INDEX IF EXISTS idx_user_oauth_links_provider_uid;
CREATE UNIQUE INDEX idx_user_oauth_links_identity
    ON user_oauth_links (provider_id, identity_source, provider_uid);

-- Attempts started under the old schema have no provider revision.
-- Leave them readable during rollout, but reject them at completion.
-- A link attempt is started by the signed-in owner of the account.
ALTER TABLE oauth_login_attempts
    ADD COLUMN provider_id UUID REFERENCES oauth_providers(id) ON DELETE CASCADE,
    ADD COLUMN provider_updated_at TIMESTAMPTZ,
    ADD COLUMN user_id UUID REFERENCES users(id) ON DELETE CASCADE;
