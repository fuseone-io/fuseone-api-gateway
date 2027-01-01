-- In an environment where an API adhered to plans, the gateway
-- configuration is written by a publication or by a writer that checks
-- every change against the adhered APIs, which marks its transaction
-- (fuseone.gateway_writer = 'checked'). An earlier binary does neither:
-- it is refused there, and writes as before elsewhere. Removing the
-- environment removes its configuration.
CREATE FUNCTION plan_writer_fence() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    env UUID := COALESCE(NEW.environment_id, OLD.environment_id);
BEGIN
    IF current_setting('fuseone.plan_binding_writer', true) = 'publication'
            OR current_setting('fuseone.gateway_writer', true) = 'checked' THEN
        RETURN COALESCE(NEW, OLD);
    END IF;
    IF EXISTS (SELECT 1 FROM api_plan_adhesions WHERE environment_id = env)
            AND EXISTS (SELECT 1 FROM environments WHERE id = env) THEN
        RAISE EXCEPTION 'APIs of this environment are protected by plans: its gateway configuration is written by a release that checks them'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'plan_writer_checked';
    END IF;
    RETURN COALESCE(NEW, OLD);
END
$$;
CREATE TRIGGER plan_writer_fence BEFORE INSERT OR UPDATE OR DELETE ON gateway_resources
    FOR EACH ROW EXECUTE FUNCTION plan_writer_fence();
