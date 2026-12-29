-- Event API promotions have no place before this release.
DELETE FROM promotion_requests WHERE event_api_id IS NOT NULL;
DROP INDEX IF EXISTS idx_promotion_requests_event_api;
ALTER TABLE promotion_requests
    DROP CONSTRAINT IF EXISTS promotion_requests_subject_check,
    DROP COLUMN IF EXISTS event_api_id,
    ALTER COLUMN api_definition_id SET NOT NULL;

-- One deployment per Event API, as before: the default environment's, or
-- else the latest. The routes of the others stay in their environments,
-- labeled with the Event API.
UPDATE event_apis ea SET route_ids = d.route_ids, deployed_at = d.deployed_at, deployed_by = d.deployed_by
FROM (
    SELECT DISTINCT ON (d.event_api_id) d.event_api_id, d.route_ids, d.deployed_at, d.deployed_by
    FROM event_api_deployments d JOIN environments e ON e.id = d.environment_id
    ORDER BY d.event_api_id, e.is_default DESC, d.deployed_at DESC
) d
WHERE ea.id = d.event_api_id;
UPDATE event_apis SET route_ids = '[]', deployed_at = NULL, deployed_by = NULL
    WHERE id NOT IN (SELECT event_api_id FROM event_api_deployments);

DROP TABLE event_api_deployments;
DROP FUNCTION IF EXISTS sync_event_api_status();
