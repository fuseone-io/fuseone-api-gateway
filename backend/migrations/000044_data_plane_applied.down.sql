ALTER TABLE data_planes DROP COLUMN IF EXISTS apply_error;
ALTER TABLE data_planes DROP COLUMN IF EXISTS refused_revision;
ALTER TABLE data_planes DROP COLUMN IF EXISTS applied_at;
ALTER TABLE data_planes DROP COLUMN IF EXISTS applied_revision;
ALTER TABLE data_planes DROP COLUMN IF EXISTS stream_addr;
ALTER TABLE data_planes DROP COLUMN IF EXISTS stream_id;
