-- A route of an API in plans mode is stored in gateway_resources as a stub
-- that matches what the route matches and answers 503: an earlier control
-- plane, and a stream of a gateway that does not enforce plans, serve that
-- stub. The route itself, with its service and plugins, is in
-- plan_bound_routes and reaches only the streams that enforce plans. Both
-- are written by the API's publication alone.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM gateway_resources WHERE kind = 'routes' AND value ? 'plan_binding') THEN
        RAISE EXCEPTION 'routes are bound to plans in their earlier stored form: no release publishes them; remove them first';
    END IF;
END
$$;

CREATE TABLE plan_bound_routes (
    environment_id UUID NOT NULL,
    kind           TEXT NOT NULL DEFAULT 'routes' CHECK (kind = 'routes'),
    resource_id    TEXT NOT NULL,
    value          JSONB NOT NULL,
    revision       BIGINT NOT NULL,
    PRIMARY KEY (environment_id, kind, resource_id),
    FOREIGN KEY (environment_id, kind, resource_id)
        REFERENCES gateway_resources (environment_id, kind, resource_id) ON DELETE CASCADE
);

CREATE FUNCTION plan_bound_routes_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF current_setting('fuseone.plan_binding_writer', true) = 'publication' THEN
        RETURN COALESCE(NEW, OLD);
    END IF;
    -- The stub went (only a publication or its environment's removal
    -- takes it): the route goes with it.
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM gateway_resources g
            WHERE g.environment_id = OLD.environment_id AND g.kind = OLD.kind AND g.resource_id = OLD.resource_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'a route of an API protected by plans is written by the deployment of its API'
        USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_binding_owned';
END
$$;
CREATE TRIGGER plan_bound_routes_guard BEFORE INSERT OR UPDATE OR DELETE ON plan_bound_routes
    FOR EACH ROW EXECUTE FUNCTION plan_bound_routes_guard();

-- 000072, and a stored bound route (the stub) changes by its publication
-- alone; it goes with its environment.
CREATE OR REPLACE FUNCTION plan_binding_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    stored JSONB;
BEGIN
    IF current_setting('fuseone.plan_binding_writer', true) = 'publication' THEN
        RETURN COALESCE(NEW, OLD);
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF OLD.kind = 'routes' AND OLD.value ? 'plan_binding'
                AND EXISTS (SELECT 1 FROM environments WHERE id = OLD.environment_id) THEN
            RAISE EXCEPTION 'this route serves an API protected by plans: its deployment removes it'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_binding_owned';
        END IF;
        RETURN OLD;
    END IF;
    IF NEW.kind <> 'routes' THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' THEN
        IF OLD.value ? 'plan_binding' AND NEW.value IS DISTINCT FROM OLD.value THEN
            RAISE EXCEPTION 'this route serves an API protected by plans: its deployment writes it'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_binding_owned';
        END IF;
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

-- The lease revision a stream last confirmed serving (NULL: none): an
-- adhered API is active once every gateway serving its environment
-- confirmed one at or past the revision of its routes.
-- 000067 is of an earlier release; when it arrives later it makes the column itself.
ALTER TABLE IF EXISTS data_plane_streams ADD COLUMN IF NOT EXISTS confirmed_lease_revision BIGINT;

-- Projections stored before this release are made again, at a new access
-- generation: gateways get them with new leases.
UPDATE plan_access_generations SET desired = desired + 1, updated_at = NOW() WHERE materialized > 0;
