-- A rolled back promotion was deployed: it is kept as deployed, without
-- its rollback, which the older schema cannot hold.
UPDATE promotion_requests SET status = 'deployed' WHERE status = 'rolled_back';

DROP TRIGGER IF EXISTS clear_deployment_promotion ON api_deployments;
DROP FUNCTION IF EXISTS clear_deployment_promotion();
ALTER TABLE api_deployments
    DROP COLUMN IF EXISTS promotion_request_id;

ALTER TABLE promotion_requests
    DROP CONSTRAINT IF EXISTS promotion_requests_status_check,
    ADD CONSTRAINT promotion_requests_status_check
        CHECK (status IN ('pending', 'approved', 'rejected', 'deployed', 'failed')),
    DROP CONSTRAINT IF EXISTS promotion_requests_previous_snapshot_check,
    DROP COLUMN IF EXISTS target_previous_state,
    DROP COLUMN IF EXISTS target_previous_snapshot,
    DROP COLUMN IF EXISTS target_previous_promotion_id,
    DROP COLUMN IF EXISTS rolled_back_by,
    DROP COLUMN IF EXISTS rolled_back_at;
