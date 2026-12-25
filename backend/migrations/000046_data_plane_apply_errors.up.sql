-- What of the revision a data plane serves it could not build, one line
-- each ("route r1: script: ..."): those resources answer 503 or are left
-- out while the rest is served. Empty when it built all of it.
ALTER TABLE data_planes ADD COLUMN IF NOT EXISTS apply_errors TEXT[] NOT NULL DEFAULT '{}';
