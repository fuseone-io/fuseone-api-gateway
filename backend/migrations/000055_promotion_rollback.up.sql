-- A promotion's rollback: what the target held before the promotion was
-- deployed there, and who rolled it back.
--
-- target_previous_state is 'snapshot' when the target had a deployment of
-- the API (its snapshot is target_previous_snapshot, and the promotion
-- that deployment was of, if any, target_previous_promotion_id), 'none'
-- when it had none, and NULL when it is not known: a promotion deployed
-- before this migration, or a target whose deployment kept no snapshot.
-- Only 'snapshot' can be rolled back.
ALTER TABLE promotion_requests
    ADD COLUMN IF NOT EXISTS target_previous_state TEXT
        CHECK (target_previous_state IN ('snapshot', 'none')),
    ADD COLUMN IF NOT EXISTS target_previous_snapshot JSONB,
    ADD COLUMN IF NOT EXISTS target_previous_promotion_id UUID
        REFERENCES promotion_requests(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS rolled_back_by UUID REFERENCES users(id),
    ADD COLUMN IF NOT EXISTS rolled_back_at TIMESTAMPTZ;

ALTER TABLE promotion_requests
    DROP CONSTRAINT IF EXISTS promotion_requests_previous_snapshot_check,
    ADD CONSTRAINT promotion_requests_previous_snapshot_check
        CHECK ((target_previous_state IS NOT DISTINCT FROM 'snapshot') = (target_previous_snapshot IS NOT NULL)),
    DROP CONSTRAINT IF EXISTS promotion_requests_status_check,
    ADD CONSTRAINT promotion_requests_status_check
        CHECK (status IN ('pending', 'approved', 'rejected', 'deployed', 'failed', 'rolled_back'));

-- The promotion a deployment is of: NULL for a deploy of the API, and for
-- deployments made before this migration. A promotion is rolled back only
-- while the target holds its deployment.
ALTER TABLE api_deployments
    ADD COLUMN IF NOT EXISTS promotion_request_id UUID
        REFERENCES promotion_requests(id) ON DELETE SET NULL;

-- Any redeploy clears it, the same definition's included, also from a
-- writer that does not know the column (a binary from before this
-- migration). A promotion sets it afterwards, with an UPDATE of that column
-- alone in the deployment's transaction.
CREATE OR REPLACE FUNCTION clear_deployment_promotion() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.promotion_request_id := NULL;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER clear_deployment_promotion
    BEFORE UPDATE OF definition_snapshot ON api_deployments
    FOR EACH ROW EXECUTE FUNCTION clear_deployment_promotion();
