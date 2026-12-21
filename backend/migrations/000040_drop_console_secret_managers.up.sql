-- The console's own secret manager list: nothing read it. Secret managers
-- are the gateway's (secrets/<type>/<name>, recorded for the control plane).
DROP TABLE IF EXISTS secret_managers;
