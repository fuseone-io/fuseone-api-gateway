-- A route's plan_binding ties it to an API deployment in plans mode: the
-- gateway decides its calls by that API's plans. Only the publication of
-- that deployment writes it, marking its transaction; no other writer
-- creates, removes, changes or moves one, nor deletes a bound route: the
-- console's generic editor, an import, a restore, or an earlier binary.
CREATE FUNCTION plan_binding_guard() RETURNS trigger LANGUAGE plpgsql AS $$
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
CREATE TRIGGER plan_binding_guard BEFORE INSERT OR UPDATE OR DELETE ON gateway_resources
    FOR EACH ROW EXECUTE FUNCTION plan_binding_guard();
