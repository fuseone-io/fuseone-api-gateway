ALTER TABLE IF EXISTS data_plane_streams DROP COLUMN IF EXISTS confirmed_lease_revision;
DROP TABLE IF EXISTS plan_bound_routes;
DROP FUNCTION IF EXISTS plan_bound_routes_guard();
CREATE OR REPLACE FUNCTION plan_binding_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    stored JSONB;
BEGIN
    IF current_setting('fuseone.plan_binding_writer', true) = 'publication' THEN
        RETURN COALESCE(NEW, OLD);
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF OLD.kind = 'routes' AND OLD.value ? 'plan_binding' THEN
            RAISE EXCEPTION 'this route serves an API protected by plans: its deployment removes it'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_binding_owned';
        END IF;
        RETURN OLD;
    END IF;
    IF NEW.kind <> 'routes' THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' THEN
        stored := OLD.value->'plan_binding';
    ELSE
        -- An upsert of an existing route runs this first: compare with it.
        SELECT value->'plan_binding' INTO stored FROM gateway_resources
        WHERE environment_id = NEW.environment_id AND kind = NEW.kind AND resource_id = NEW.resource_id;
        IF NOT NEW.value ? 'plan_binding' THEN
            RETURN NEW;
        END IF;
    END IF;
    IF (NEW.value->'plan_binding') IS DISTINCT FROM stored THEN
        RAISE EXCEPTION 'a route''s plan binding is written by the deployment of its API'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_binding_owned';
    END IF;
    RETURN NEW;
END
$$;
