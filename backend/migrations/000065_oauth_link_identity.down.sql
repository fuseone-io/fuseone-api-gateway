-- Install the legacy constraint first. A subject can occur at multiple
-- sources. If it cannot be represented on the old schema, stop before any
-- destructive DDL and have an operator review the conflicting identities.
CREATE UNIQUE INDEX idx_user_oauth_links_provider_uid
    ON user_oauth_links (provider, provider_uid);

-- Do not let an unfinished link become a login on the older backend.
DELETE FROM oauth_login_attempts;
ALTER TABLE oauth_login_attempts
    DROP COLUMN user_id,
    DROP COLUMN provider_id,
    DROP COLUMN provider_updated_at;

DROP INDEX idx_user_oauth_links_identity;
ALTER TABLE user_oauth_links
    DROP COLUMN identity_source,
    DROP COLUMN provider_id;
