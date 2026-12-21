-- The console's own secret manager list: nothing reads it any more. Secret
-- managers are the gateway's (secrets/<type>/<name>, recorded for the
-- control plane). Drop the list only when it is empty: managers someone
-- added there stay, active or not, until they are added again under
-- Secrets and the table is dropped by hand. The check and the drop hold the
-- same lock, so a row written in between cannot be lost.
DO $$
DECLARE
    kept bigint;
BEGIN
    IF to_regclass('public.secret_managers') IS NULL THEN
        RETURN;
    END IF;
    LOCK TABLE secret_managers IN ACCESS EXCLUSIVE MODE;
    SELECT count(*) INTO kept FROM secret_managers;
    IF kept = 0 THEN
        DROP TABLE secret_managers;
    ELSE
        RAISE WARNING 'secret_managers keeps % secret manager(s) the console no longer reads: add them again under Secrets, then DROP TABLE secret_managers', kept;
    END IF;
END
$$;
