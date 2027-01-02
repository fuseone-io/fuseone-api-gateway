-- Whether a stream's gateway reported an earlier configuration left in
-- its cache (it could neither write the cache nor remove it): such a
-- stream confirms nothing and takes no adhered API's traffic until it
-- reports clean again.
-- 000067 is of an earlier release; when it arrives later it makes the column itself.
ALTER TABLE IF EXISTS data_plane_streams ADD COLUMN IF NOT EXISTS cache_unsafe BOOLEAN NOT NULL DEFAULT FALSE;
