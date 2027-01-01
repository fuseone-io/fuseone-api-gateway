-- Once an API adhered to plans in an environment, the legacy dependencies
-- the adhesion check refused stay out, whoever writes them: the console,
-- the portal, an import or a restore. Portal plans and subscriptions have
-- no environment, so one adhesion anywhere keeps them out; consumers bound
-- to the API's service are kept out of that environment.
--
-- The adhesion takes these locks exclusively before it checks, and every
-- writer here takes them shared before it looks for an adhesion: whichever
-- commits first, the other sees it.
CREATE FUNCTION plan_adhesion_dependencies() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    service TEXT;
BEGIN
    IF TG_TABLE_NAME = 'gateway_resources' THEN
        service := NEW.value->'labels'->>'_fuseone_service';
        IF service IS NULL THEN
            RETURN NEW;
        END IF;
        PERFORM pg_advisory_xact_lock_shared(hashtextextended('plan-deps-env:' || NEW.environment_id::text, 0));
        IF EXISTS (SELECT 1 FROM api_plan_adhesions a JOIN api_deployments d
                ON d.api_definition_id = a.api_definition_id AND d.environment_id = a.environment_id
                WHERE a.environment_id = NEW.environment_id AND d.service_id = service) THEN
            RAISE EXCEPTION 'this API adhered to plans in this environment: its consumers are its subscriptions'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_adhesion_dependencies';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'subscriptions' THEN
        IF NEW.status NOT IN ('pending', 'active', 'suspended') OR (TG_OP = 'UPDATE'
                AND OLD.status = NEW.status AND OLD.api_definition_id = NEW.api_definition_id) THEN
            RETURN NEW;
        END IF;
    END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('plan-deps:' || NEW.api_definition_id::text, 0));
    IF EXISTS (SELECT 1 FROM api_plan_adhesions WHERE api_definition_id = NEW.api_definition_id) THEN
        RAISE EXCEPTION 'this API adhered to plans: it is offered and subscribed through its plans'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_adhesion_dependencies';
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER plan_adhesion_keeps_portal_plans BEFORE INSERT OR UPDATE ON api_plans
    FOR EACH ROW EXECUTE FUNCTION plan_adhesion_dependencies();
CREATE TRIGGER plan_adhesion_keeps_subscriptions BEFORE INSERT OR UPDATE ON subscriptions
    FOR EACH ROW EXECUTE FUNCTION plan_adhesion_dependencies();
CREATE TRIGGER plan_adhesion_keeps_consumers BEFORE INSERT OR UPDATE ON gateway_resources
    FOR EACH ROW WHEN (NEW.kind = 'consumers') EXECUTE FUNCTION plan_adhesion_dependencies();
